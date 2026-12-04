//go:build !noui

package herdr

import "embed"

const HasEmbeddedMods = true

//go:embed mods/livery-launcher/main.js mods/livery-launcher/mod.json mods/livery-launcher/keys.json mods/livery-launcher/RECIPE.md mods/livery-harnesses/main.js mods/livery-harnesses/mod.json mods/livery-harnesses/keys.json mods/livery-harnesses/RECIPE.md
var EmbeddedModFS embed.FS
