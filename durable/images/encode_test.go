package images_test

import (
	"context"
	"testing"

	"github.com/MichaelKinsy/PiG/durable/images"
	"github.com/MichaelKinsy/PiG/durable/images/piimages"
	piimagescf "github.com/MichaelKinsy/PiG/durable/images/piimages/cloudflare"
	piimagesnode "github.com/MichaelKinsy/PiG/durable/images/piimages/node"
	"github.com/MichaelKinsy/PiG/durable/tools"
)

// Ports packages/durable/test/images-encode.test.ts (Pi ERNDL-1340):
// an image declared under a different inline MIME type than its bytes is never returned unchanged.
func TestMayReturnAsIsRequiresBytesToMatchDeclaredMimeType(t *testing.T) {
	pngBytes := encodePNG(t, pixels(4, 4))
	limits := tools.DEFAULT_IMAGE_LIMITS
	if !images.MayReturnAsIs(pngBytes, "image/png", 1, limits) {
		t.Fatal("matching PNG bytes should be allowed as-is")
	}
	if images.MayReturnAsIs(pngBytes, "image/jpeg", 1, limits) {
		t.Fatal("PNG bytes declared as image/jpeg must NOT be returned as-is")
	}
	if images.MayReturnAsIs(pngBytes, "image/png", 6, limits) {
		t.Fatal("non-upright orientation must NOT be returned as-is")
	}

	// End-to-end through CreatePhotonImages and CreatePiImages: PNG bytes declared as image/jpeg are re-encoded.
	for name, proc := range map[string]tools.ImageProcessor{
		"photon":              images.CreatePhotonImages(),
		"piimages":            piimages.CreatePiImages(nil),
		"piimages-cloudflare": piimagescf.CreateCloudflarePiImages(),
	} {
		prepared, err := proc.Prepare(context.Background(), pngBytes, "image/jpeg", limits)
		if err != nil || prepared == nil {
			t.Fatalf("%s: Prepare = %+v, %v", name, prepared, err)
		}
		if prepared.Data == tools.ToBase64(pngBytes) && prepared.MimeType == "image/jpeg" {
			t.Fatalf("%s: returned raw PNG bytes under declared image/jpeg mimeType", name)
		}
	}

	workerFalse := false
	nodeProc, err := piimagesnode.CreateNodePiImages(&piimagesnode.NodePiImagesOptions{Worker: &workerFalse})
	if err != nil {
		t.Fatalf("CreateNodePiImages: %v", err)
	}
	prepared, err := nodeProc.Prepare(context.Background(), pngBytes, "image/png", limits)
	if err != nil || prepared == nil || prepared.Data != tools.ToBase64(pngBytes) || prepared.MimeType != "image/png" {
		t.Fatalf("CreateNodePiImages Prepare = %+v, %v", prepared, err)
	}
}

type fakeEncoder struct {
	shrinks []tools.ImageSize
	pngSize int
	jpgSize map[uint8]int
}

func (f *fakeEncoder) Shrink(s tools.ImageSize) { f.shrinks = append(f.shrinks, s) }
func (f *fakeEncoder) PNG() ([]byte, error) {
	if f.pngSize <= 0 {
		return nil, nil
	}
	return make([]byte, f.pngSize), nil
}
func (f *fakeEncoder) JPEG(q uint8) ([]byte, error) {
	n := f.jpgSize[q]
	if n <= 0 {
		return nil, nil
	}
	return make([]byte, n), nil
}

func TestEncodeToFitPolicy(t *testing.T) {
	enc := &fakeEncoder{pngSize: 100, jpgSize: map[uint8]int{80: 90, 70: 50, 55: 30, 40: 10}}
	from := tools.ImageSize{Width: 400, Height: 200}
	first := images.FittedSize(from, tools.ImageLimits{MaxWidth: 200, MaxHeight: 200, MaxBytes: 40})
	if first != (tools.ImageSize{Width: 200, Height: 100}) {
		t.Fatalf("FittedSize = %+v, want 200x100", first)
	}
	// maxBytes=40 fits 30 raw bytes (base64 len = 40) -> JPEG quality 55 without shrinking past first.
	res, err := images.EncodeToFit(context.Background(), enc, from, first, "image/png", 40)
	if err != nil || res == nil {
		t.Fatalf("EncodeToFit = %+v, %v", res, err)
	}
	if res.MimeType != "image/jpeg" || res.ConvertedFrom != "image/png" {
		t.Fatalf("MimeType=%q ConvertedFrom=%q", res.MimeType, res.ConvertedFrom)
	}
	if res.Resized == nil || res.Resized.From != from || res.Resized.To != first {
		t.Fatalf("Resized = %+v", res.Resized)
	}
	if len(enc.shrinks) != 0 {
		t.Fatalf("unexpected shrinks before first round fit: %+v", enc.shrinks)
	}
}
