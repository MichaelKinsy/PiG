// Package images is the image processor of pi-durable: it prepares the images read returns so the model can take them.
//
// Ports packages/durable/src/images/index.ts.
package images

import (
	"context"
	"errors"
	"image"
	"image/color"
	"math"

	"github.com/MichaelKinsy/PiG/durable/tools"
	"github.com/MichaelKinsy/PiG/internal/photonimage"
)

// jpegQualities are the JPEG qualities tried in order.
var jpegQualities = []int{80, 70, 55, 40}

// photon prepares images with no ordering of its own; CreatePhotonImages puts it behind a sequential queue.
type photon struct{}

// CreatePhotonImages is the tools.ImageProcessor for tools.CreateCodingTools and tools.CreateReadTool.
//
// An image already upright, in a format providers take inline that its bytes are, and within the limits is returned as it is, once it decodes.
// Otherwise it is turned upright by its EXIF orientation, scaled to the maximum width and height, and encoded as PNG or JPEG
// at falling qualities (JPEG first for JPEG sources), then at smaller dimensions, 3/4 at a time, until the base64 fits.
// Formats providers do not take inline (BMP) become PNG.
//
// Decoding takes the image's RGBA size in memory. The work runs on the calling goroutine, one call at a time in call order
// as on Pi's one thread, and stops at the next step when its context is cancelled.
func CreatePhotonImages() tools.ImageProcessor { return newSequential(photon{}) }

// Prepare is the image prepared to fit limits, or nil when it cannot be decoded or made to fit.
func (photon) Prepare(ctx context.Context, data []byte, mimeType string, limits tools.ImageLimits) (*tools.PreparedImage, error) {
	orientation := ExifOrientation(data)
	// Decoded even when it is returned as it is: a damaged file is an error, not an image the provider rejects.
	decoded, err := photonimage.Decode(data)
	if err != nil {
		return nil, nil
	}
	stored := tools.ImageSize{Width: decoded.Bounds().Dx(), Height: decoded.Bounds().Dy()}
	if MayReturnAsIs(data, mimeType, orientation, limits) && WithinLimits(stored, limits) {
		return &tools.PreparedImage{Data: tools.ToBase64(data), MimeType: mimeType}, nil
	}
	// An image with no pixels is not given up: the target size is at least 1x1, so the resize makes pixels of it (Photon's `resize` of an image of
	// width or height zero gives transparent black) and they are encoded. Only the rotation of such an image throws: `new PhotonImage(pixels, w, h)`
	// of zero bytes is an exception (index.ts:57-62).
	if decoded.Bounds().Empty() && orientation >= 5 {
		return nil, nil
	}
	upright := orient(toNRGBA(decoded), orientation)
	bounds := upright.Bounds()
	from := tools.ImageSize{Width: bounds.Dx(), Height: bounds.Dy()}
	first := FittedSize(from, limits)
	encoder := newPhotonEncoder(upright, first)
	prepared, err := EncodeToFit(ctx, encoder, from, first, mimeType, limits.MaxBytes)
	if errors.Is(err, errPhotonThrew) {
		// An exception of the encoder leaves `prepare` through its catch (index.ts:84-86): no image.
		return nil, nil
	}
	return prepared, err
}

// errPhotonThrew is an exception of Photon's encoders (an image with no pixels for PNG, a side over 65535 for JPEG).
var errPhotonThrew = errors.New("images: photon threw")

// jsRound is Math.round: halves round up.
func jsRound(x float64) int { return int(math.Floor(x + 0.5)) } //portlint:allow numbers callers pass a finite image size (encode.ts:46), so the floored value is an integer that fits an int

type photonEncoder struct {
	image  *image.NRGBA
	scaled *image.NRGBA
}

func newPhotonEncoder(img *image.NRGBA, first tools.ImageSize) *photonEncoder {
	e := &photonEncoder{image: img}
	e.Shrink(first)
	return e
}

func (e *photonEncoder) Shrink(size tools.ImageSize) {
	bounds := e.image.Bounds()
	if size.Width == bounds.Dx() && size.Height == bounds.Dy() {
		e.scaled = nil
		return
	}
	e.scaled = photonimage.ResizeLanczos3(e.image, size.Width, size.Height)
}

func (e *photonEncoder) current() *image.NRGBA {
	if e.scaled != nil {
		return e.scaled
	}
	return e.image
}

func (e *photonEncoder) PNG() ([]byte, error) {
	b, err := photonimage.EncodePNG(e.current())
	if err != nil {
		return nil, errPhotonThrew
	}
	return b, nil
}

func (e *photonEncoder) JPEG(quality uint8) ([]byte, error) {
	b, err := photonimage.EncodeJPEG(e.current(), quality)
	if err != nil {
		return nil, errPhotonThrew
	}
	return b, nil
}

func toNRGBA(img image.Image) *image.NRGBA {
	bounds := img.Bounds()
	out := image.NewNRGBA(image.Rect(0, 0, bounds.Dx(), bounds.Dy()))
	for y := range bounds.Dy() {
		for x := range bounds.Dx() {
			out.SetNRGBA(x, y, color.NRGBAModel.Convert(img.At(bounds.Min.X+x, bounds.Min.Y+y)).(color.NRGBA))
		}
	}
	return out
}

// orient is img turned upright for EXIF orientation: 2 mirrors it, 3 turns it half way, 4 flips it vertically, and 5 to 8
// swap its width and height.
func orient(img *image.NRGBA, orientation int) *image.NRGBA {
	if orientation == 1 {
		return img
	}
	width, height := img.Bounds().Dx(), img.Bounds().Dy()
	outWidth, outHeight := width, height
	if orientation >= 5 {
		outWidth, outHeight = height, width
	}
	out := image.NewNRGBA(image.Rect(0, 0, outWidth, outHeight))
	for y := range height {
		for x := range width {
			var outX, outY int
			switch orientation {
			case 2:
				outX, outY = width-1-x, y
			case 3:
				outX, outY = width-1-x, height-1-y
			case 4:
				outX, outY = x, height-1-y
			default:
				// Where (x, y) lands in the upright image, which is height wide.
				outX, outY = y, x
				if orientation == 6 || orientation == 7 {
					outX = height - 1 - y
				}
				if orientation == 7 || orientation == 8 {
					outY = width - 1 - x
				}
			}
			copy(out.Pix[outY*out.Stride+outX*4:outY*out.Stride+outX*4+4], img.Pix[y*img.Stride+x*4:y*img.Stride+x*4+4])
		}
	}
	return out
}
