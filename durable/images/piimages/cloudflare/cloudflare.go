// Package cloudflare is `@earendil-works/pi-durable/images/pi-images/cloudflare`.
//
// Ports packages/durable/src/images/pi-images/cloudflare.ts (Pi ERNDL-1340).
package cloudflare

import (
	"github.com/MichaelKinsy/PiG/durable/images/piimages"
	"github.com/MichaelKinsy/PiG/durable/tools"
)

// CreateCloudflarePiImages returns CreatePiImages configured for Cloudflare Workers / Durable Objects (idleMs: 0).
func CreateCloudflarePiImages() tools.ImageProcessor {
	zero := 0
	return piimages.CreatePiImages(&piimages.PiImagesOptions{IdleMs: &zero})
}
