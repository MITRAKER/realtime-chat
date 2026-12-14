// Command server runs the real-time chat server.
//
// Configuration comes from environment variables, so the same binary runs
// on a laptop, in CI and in production with nothing secret in the code:
//
//	ADDR          address to listen on (default ":8080")
//	DATABASE_URL  PostgreSQL URL; if empty, data is kept in memory only
//	JWT_SECRET    secret for signing login tokens, at least 32 bytes;
//	              if empty, a random one is made (logins reset on restart)
//	TOKEN_TTL     how long a login lasts (default "24h")
//	REDIS_URL     Redis URL; set it to run several servers as one cluster
//	NODE_ID       this server's name in the cluster (default: host name)
//	MAX_CONNECTIONS  WebSocket connections this server serves at once
//	              (default 10000)
//
// `realtime-chat healthcheck` asks a running server on this machine
// whether it is alive, for container health checks: the image has no shell
// and no curl.
package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/MITRAKER/realtime-chat/internal/app"
	"github.com/MITRAKER/realtime-chat/internal/auth"
	"github.com/MITRAKER/realtime-chat/internal/chat"
	"github.com/MITRAKER/realtime-chat/internal/cluster"
	"github.com/MITRAKER/realtime-chat/internal/postgres"
	"github.com/MITRAKER/realtime-chat/web"
)

// version is replaced at build time by the release tooling:
//
//	go build -ldflags "-X main.version=v0.3.0" ./cmd/server
var version = "dev"

// shutdownTimeout is how long requests already running, and chat
// connections saying goodbye, may take to finish once the server is told
// to stop.
const shutdownTimeout = 10 * time.Second

// defaultMaxConnections is how many WebSockets one server serves at once
// unless MAX_CONNECTIONS says otherwise. Each costs about 20 KB for its
// goroutines and buffers, so 10000 is about 200 MB.
const defaultMaxConnections = 10_000

func main() {
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		if err := healthcheck(context.Background(), os.Getenv); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if err := run(context.Background(), os.Getenv, nil); err != nil {
		slog.Error("server failed", "err", err)
		os.Exit(1)
	}
}

// config is everything the server reads from its environment.
type config struct {
	addr        string
	databaseURL string
	jwtSecret   []byte
	tokenTTL    time.Duration
	redisURL    string
	nodeID      string
	maxConns    int
}

// loadConfig reads the configuration through getenv: os.Getenv in
// production, a map lookup in tests.
func loadConfig(getenv func(string) string) (config, error) {
	ttl, err := time.ParseDuration(cmp.Or(getenv("TOKEN_TTL"), "24h"))
	if err != nil {
		return config{}, fmt.Errorf("TOKEN_TTL: %w", err)
	}
	if ttl <= 0 {
		return config{}, fmt.Errorf("TOKEN_TTL must be positive, got %v", ttl)
	}
	secret, err := jwtSecret(getenv("JWT_SECRET"))
	if err != nil {
		return config{}, err
	}
	maxConns, err := strconv.Atoi(cmp.Or(getenv("MAX_CONNECTIONS"), strconv.Itoa(defaultMaxConnections)))
	if err != nil || maxConns < 1 {
		return config{}, fmt.Errorf("MAX_CONNECTIONS must be a positive number, got %q", getenv("MAX_CONNECTIONS"))
	}
	return config{
		addr:        cmp.Or(getenv("ADDR"), ":8080"),
		databaseURL: getenv("DATABASE_URL"),
		jwtSecret:   secret,
		tokenTTL:    ttl,
		redisURL:    getenv("REDIS_URL"),
		nodeID:      cmp.Or(getenv("NODE_ID"), hostname()),
		maxConns:    maxConns,
	}, nil
}

// hostname names this server in the cluster when NODE_ID isn't set. In
// Docker it is the container ID, which is different for every container.
func hostname() string {
	name, err := os.Hostname()
	if err != nil || name == "" {
		return "server"
	}
	return name
}

// jwtSecret checks JWT_SECRET's value, or makes a random secret for local
// development when it is empty.
func jwtSecret(fromEnv string) ([]byte, error) {
	if fromEnv != "" {
		if len(fromEnv) < auth.MinSecretLength {
			return nil, fmt.Errorf("JWT_SECRET must be at least %d characters", auth.MinSecretLength)
		}
		return []byte(fromEnv), nil
	}
	slog.Warn("JWT_SECRET not set: using a random secret, so everyone is logged out when the server restarts")
	b := make([]byte, auth.MinSecretLength)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	return b, nil
}

// stores is where accounts and messages live.
type stores struct {
	users    auth.UserStore
	messages chat.Store
	ready    func(*http.Request) error // nil means always ready
	close    func()
}

// openStores uses PostgreSQL when databaseURL is set, and memory otherwise.
func openStores(ctx context.Context, databaseURL string) (stores, error) {
	if databaseURL == "" {
		slog.Warn("DATABASE_URL not set: accounts and messages are kept in memory and lost on restart")
		return stores{
			users:    auth.NewMemoryUserStore(),
			messages: chat.NewMemoryStore(500),
			close:    func() {},
		}, nil
	}
	pool, err := postgres.Open(ctx, databaseURL)
	if err != nil {
		return stores{}, err
	}
	if err = postgres.Migrate(ctx, pool); err != nil {
		pool.Close()
		return stores{}, fmt.Errorf("migrate: %w", err)
	}
	slog.Info("using PostgreSQL")
	return stores{
		users:    postgres.NewUserStore(pool),
		messages: postgres.NewMessageStore(pool),
		ready:    func(r *http.Request) error { return pool.Ping(r.Context()) },
		close:    pool.Close, // waits for queries still running to finish
	}, nil
}

// clustering is how this server works with the others: a bus to share
// events and a limiter to share message counts. Both are nil, and ready
// always says yes, when the server runs alone.
type clustering struct {
	bus     chat.Bus
	limiter chat.MessageLimiter
	ready   func(*http.Request) error
	close   func()
}

// openCluster connects to Redis when redisURL is set.
func openCluster(ctx context.Context, redisURL string) (clustering, error) {
	if redisURL == "" {
		return clustering{
			limiter: chat.NewMemoryLimiter(chat.DefaultMessageLimit, chat.DefaultMessageWindow),
			ready:   func(*http.Request) error { return nil },
			close:   func() {},
		}, nil
	}
	rdb, err := cluster.Open(ctx, redisURL)
	if err != nil {
		return clustering{}, err
	}
	slog.Info("using Redis: this server is part of a cluster")
	return clustering{
		bus:     cluster.NewBus(rdb, ""),
		limiter: cluster.NewLimiter(rdb, chat.DefaultMessageLimit, chat.DefaultMessageWindow),
		ready:   func(r *http.Request) error { return rdb.Ping(r.Context()).Err() },
		close:   func() { _ = rdb.Close() }, // exiting: nothing to do about an error
	}, nil
}

// bothReady is ready when the database and Redis both answer.
func bothReady(db, redis func(*http.Request) error) func(*http.Request) error {
	return func(r *http.Request) error {
		if db != nil {
			if err := db(r); err != nil {
				return err
			}
		}
		return redis(r)
	}
}

// healthcheck asks the server on this machine for /healthz.
func healthcheck(ctx context.Context, getenv func(string) string) error {
	_, port, err := net.SplitHostPort(cmp.Or(getenv("ADDR"), ":8080"))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+port+"/healthz", http.NoBody)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close() // only the status matters
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz answered %s", resp.Status)
	}
	return nil
}

// run builds the server from the environment and serves until ctx is
// cancelled or the process gets Ctrl+C (SIGINT) or SIGTERM.
//
// If listening isn't nil, run tells it the server's address once the
// server is ready for requests. Tests use it to learn which port the
// operating system picked for ADDR=127.0.0.1:0.
func run(ctx context.Context, getenv func(string) string, listening func(net.Addr)) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	slog.Info("starting realtime-chat", "version", version)

	cfg, err := loadConfig(getenv)
	if err != nil {
		return err
	}
	tokens, err := auth.NewTokens(cfg.jwtSecret, cfg.tokenTTL)
	if err != nil {
		return err
	}
	st, err := openStores(ctx, cfg.databaseURL)
	if err != nil {
		return err
	}
	// Closed last (defers run in reverse), after the HTTP server has stopped.
	defer st.close()
	cl, err := openCluster(ctx, cfg.redisURL)
	if err != nil {
		return err
	}
	defer cl.close()
	// Listen before the slow setup below, so a port that's already taken
	// fails at once. Connections that arrive early wait in the queue.
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", cfg.addr)
	if err != nil {
		return err
	}
	authService, err := auth.NewService(st.users, tokens, auth.DefaultBcryptCost)
	if err != nil {
		_ = ln.Close() // we never started serving, so nothing else will close it
		return err
	}

	// The hub stops as soon as we're told to shut down, and closes every
	// chat connection with "going away" (1001) so browsers can reconnect.
	// srv.Shutdown in serve can't do that part: it only waits for ordinary
	// HTTP requests, and WebSockets have left the HTTP server's hands. So
	// serve also waits for the hub (hub.Wait), or the program could end
	// before the goodbyes are sent.
	hub := chat.NewHubWith(chat.HubOptions{Node: cfg.nodeID, Bus: cl.bus})
	go hub.Run(ctx.Done())

	routes := app.Routes(app.Deps{
		Auth: authService, Tokens: tokens, Hub: hub,
		Messages: st.messages, Static: web.Files, Ready: bothReady(st.ready, cl.ready),
		Limiter: cl.limiter, MaxConnections: cfg.maxConns,
	})
	srv := app.NewHTTPServer(cfg.addr, routes, app.DefaultTimeouts())
	if listening != nil {
		listening(ln.Addr())
	}
	return serve(ctx, srv, ln, hub.Wait)
}

// serve answers requests on ln until ctx is cancelled, then shuts down
// gracefully: it stops accepting connections, lets requests already
// running (a login, say) finish, and then waits for whatever else must
// finish first (drain: the chat connections), all within shutdownTimeout.
func serve(ctx context.Context, srv *http.Server, ln net.Listener, drain func(context.Context) error) error {
	errc := make(chan error, 1)
	go func() {
		slog.Info("listening", "addr", ln.Addr().String())
		errc <- srv.Serve(ln)
	}()
	select {
	case err := <-errc:
		return err // Serve only returns early on a real error
	case <-ctx.Done():
	}
	slog.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return err
	}
	// Serve returns http.ErrServerClosed once Shutdown has begun: expected.
	if err := <-errc; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	if err := drain(shutdownCtx); err != nil {
		return fmt.Errorf("waiting for chat connections to close: %w", err)
	}
	return nil
}
