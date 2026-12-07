// Package deploy embeds the installer and unit files so the pool server can
// hand them to a joining host (GET /install.sh, GET /deploy/NAME).
package deploy

import "embed"

//go:embed install.sh uninstall.sh *.service *.timer
var FS embed.FS
