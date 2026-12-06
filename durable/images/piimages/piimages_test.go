package piimages_test

import (
	"bytes"
	"context"
	"image"
	"image/png"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MichaelKinsy/PiG/durable/images/piimages"
	piimagesnode "github.com/MichaelKinsy/PiG/durable/images/piimages/node"
	"github.com/MichaelKinsy/PiG/durable/tools"
)

func tinyPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewNRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// Ports packages/durable/test/images-pi-images.test.ts "onDropped" (Pi e0f20e32a8, 53fdc1b580, ERNDL-1340).
func TestPiImagesOnDroppedFiresOncePerIdleBurst(t *testing.T) {
	var dropped atomic.Int32
	dropCh := make(chan struct{}, 4)
	idleMs := 40
	proc := piimages.CreatePiImages(&piimages.PiImagesOptions{
		IdleMs: &idleMs,
		OnDropped: func() {
			dropped.Add(1)
			dropCh <- struct{}{}
		},
	})
	raw := tinyPNG(t)
	if _, err := proc.Prepare(context.Background(), raw, "image/png", tools.DEFAULT_IMAGE_LIMITS); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if _, err := proc.Prepare(context.Background(), raw, "image/png", tools.DEFAULT_IMAGE_LIMITS); err != nil {
		t.Fatal(err)
	}
	if got := dropped.Load(); got != 0 {
		t.Fatalf("dropped during active burst = %d, want 0", got)
	}
	select {
	case <-dropCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for first OnDropped")
	}
	if got := dropped.Load(); got != 1 {
		t.Fatalf("dropped after first idle = %d, want 1", got)
	}
	if _, err := proc.Prepare(context.Background(), raw, "image/png", tools.DEFAULT_IMAGE_LIMITS); err != nil {
		t.Fatal(err)
	}
	select {
	case <-dropCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for second OnDropped")
	}
	if got := dropped.Load(); got != 2 {
		t.Fatalf("dropped after second idle = %d, want 2", got)
	}
}

func TestNodePiImagesOnDroppedOnCallingGoroutine(t *testing.T) {
	dropCh := make(chan struct{}, 1)
	workerFalse := false
	zero := 0
	proc, err := piimagesnode.CreateNodePiImages(&piimagesnode.NodePiImagesOptions{
		Worker:    &workerFalse,
		IdleMs:    &zero,
		OnDropped: func() { dropCh <- struct{}{} },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := proc.Prepare(context.Background(), tinyPNG(t), "image/png", tools.DEFAULT_IMAGE_LIMITS); err != nil {
		t.Fatal(err)
	}
	select {
	case <-dropCh:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for NodePiImages OnDropped")
	}
}
