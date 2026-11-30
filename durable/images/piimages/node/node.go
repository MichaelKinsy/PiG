// Package node is `@earendil-works/pi-durable/images/pi-images/node`: CreatePiImages for Node/host runtimes,
// by default behind an idle-exiting worker goroutine.
//
// Ports packages/durable/src/images/pi-images/node.ts (Pi ERNDL-1340).
package node

import (
	imagenode "github.com/MichaelKinsy/PiG/durable/images/node"
	"github.com/MichaelKinsy/PiG/durable/images/piimages"
	"github.com/MichaelKinsy/PiG/durable/tools"
)

// NodePiImagesOptions configures CreateNodePiImages.
type NodePiImagesOptions struct {
	// Worker prepares images on a dedicated worker goroutine (default true); false runs on the calling goroutine.
	Worker *bool
	// IdleMs is how long the worker stays alive after its last image (default 30000 ms for worker mode).
	IdleMs *int
}

// CreateNodePiImages returns a tools.ImageProcessor matching `@earendil-works/pi-durable/images/pi-images/node`.
func CreateNodePiImages(options *NodePiImagesOptions) (tools.ImageProcessor, error) {
	if options == nil {
		options = &NodePiImagesOptions{}
	}
	if options.Worker != nil && !*options.Worker {
		return piimages.CreatePiImages(&piimages.PiImagesOptions{IdleMs: options.IdleMs}), nil
	}
	return imagenode.CreateNodePhotonImages(&imagenode.NodePhotonImagesOptions{
		Worker: options.Worker,
		IdleMs: options.IdleMs,
	})
}
