// Package android bundles the on-phone clipboard server with the uclip
// executable. Rebuild uclip-server.dex with server/build.sh.
package android

import _ "embed"

//go:embed uclip-server.dex
var Server []byte

// Main is the server's entry class for app_process.
const Main = "dev.uclip.Server"
