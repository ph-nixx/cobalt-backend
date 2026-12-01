// Package views embeds the HTML email templates.
package views

import "embed"

// FS holds every *.html template in this directory.
//
//go:embed *.html
var FS embed.FS
