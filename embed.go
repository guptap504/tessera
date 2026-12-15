package main

import (
	"embed"
	"io/fs"
)

//go:embed all:web/dist
var embeddedDist embed.FS

func frontendFS() (fs.FS, error) {
	return fs.Sub(embeddedDist, "web/dist")
}
