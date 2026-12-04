//go:build noui

package herdr

import "embed"

const HasEmbeddedMods = false

var EmbeddedModFS embed.FS
