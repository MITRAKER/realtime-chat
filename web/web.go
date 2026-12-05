// Package web holds the static files for the React chat app.
// The go:embed directive below bakes them into the server binary, so there
// is a single file to deploy.
package web

import (
	"embed"
	"io/fs"
)

//go:embed diagnostics/index.html all:assets
var bundle embed.FS

// Files is the frontend, or build instructions for a Go-only checkout.
var Files = staticFiles()

func staticFiles() fs.FS {
	if _, err := fs.Stat(bundle, "assets/app/index.html"); err == nil {
		return mustSub("assets/app")
	}
	return mustSub("diagnostics")
}

func mustSub(path string) fs.FS {
	files, err := fs.Sub(bundle, path)
	if err != nil {
		panic(err)
	}
	return files
}
