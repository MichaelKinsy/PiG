// Package piimages is `@earendil-works/pi-durable/images/pi-images`: an ImageProcessor sharing the exact policy of
// durable/images (encode.go) for tools.CreateCodingTools and durable/images/fit.
//
// Ports packages/durable/src/images/pi-images/index.ts and processor.ts (Pi ERNDL-1340).
package piimages

import (
	"github.com/MichaelKinsy/PiG/durable/images"
	"github.com/MichaelKinsy/PiG/durable/tools"
)

// DefaultIdleMs is how long an idle lifetime keeps an instance after the last image unless told otherwise (1 s).
const DefaultIdleMs = 1000

// PiImagesOptions configures CreatePiImages.
type PiImagesOptions struct {
	// IdleMs is how long a WASM instance would stay after the last image in JS. Go decodes natively without a
	// retained WASM linear memory, so this field is accepted for API parity.
	IdleMs *int
}

// CreatePiImages returns an ImageProcessor following durable/images' shared encode policy.
// Go executes natively without requiring a compiled WebAssembly.Module.
func CreatePiImages(_ *PiImagesOptions) tools.ImageProcessor {
	return images.CreatePhotonImages()
}
