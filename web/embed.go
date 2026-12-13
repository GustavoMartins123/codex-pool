package web

import "embed"

// Dist contains the built Signal Room assets used by the server binary.
// The frontend build populates dist before the Go package is compiled.
//
//go:embed dist/index.html dist/assets/*
var Dist embed.FS
