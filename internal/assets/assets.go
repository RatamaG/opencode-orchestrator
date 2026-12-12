// Package assets embeds the static files served by the dashboard.
package assets

import "embed"

// Pokemon holds the generation-V style animated sprites used for the large
// character on each task card, one GIF per roster variant (charVariant 0-5),
// plus a cropped static PNG per variant for the small desk/bench icons.
//
//go:embed pokemon/*.gif pokemon/*.png
var Pokemon embed.FS
