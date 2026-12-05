package images

// Ports packages/durable/src/images/encode.ts (Pi ERNDL-1340).
// The policy every image processor shares: when an image may go back as-is, the size it is fitted to,
// and the encode loop (PNG then JPEG at falling qualities, or JPEG first for a JPEG source; then 3/4 smaller
// each round down to 1x1 until base64 fits maxBytes).

import (
	"context"
	"encoding/base64"
	"math"
	"slices"

	"github.com/MichaelKinsy/PiG/durable/tools"
)

// ImageEncoder is a processor's upright image, starting at the fitted size, encoded at the sizes EncodeToFit asks for.
type ImageEncoder interface {
	// Shrink scales the image down to size (smaller than its current size) for subsequent encodings.
	Shrink(size tools.ImageSize)
	// PNG returns the image encoded as PNG, or nil/error when it cannot be encoded.
	PNG() ([]byte, error)
	// JPEG returns the image encoded as JPEG at quality, or nil/error when it cannot be encoded.
	JPEG(quality uint8) ([]byte, error)
}

// MayReturnAsIs reports whether an image may go back unchanged (its pixel dimensions aside):
// a type providers take inline that its bytes actually are (never under a mismatched declared type),
// already upright (EXIF orientation 1), and its base64 within limits.MaxBytes.
func MayReturnAsIs(data []byte, mimeType string, orientation int, limits tools.ImageLimits) bool {
	return tools.INLINE_IMAGE_TYPES[mimeType] &&
		tools.DetectSupportedImageMimeType(data) == mimeType &&
		orientation == 1 &&
		tools.Base64Length(int64(len(data))) <= int64(limits.MaxBytes)
}

// WithinLimits reports whether size is within limits.MaxWidth and limits.MaxHeight.
func WithinLimits(size tools.ImageSize, limits tools.ImageLimits) bool {
	return size.Width <= limits.MaxWidth && size.Height <= limits.MaxHeight
}

// FittedSize returns the largest size within limits.MaxWidth and limits.MaxHeight preserving size's aspect ratio,
// never enlarging, and at least 1x1.
func FittedSize(size tools.ImageSize, limits tools.ImageLimits) tools.ImageSize {
	scale := math.Min(1, math.Min(float64(limits.MaxWidth)/float64(size.Width), float64(limits.MaxHeight)/float64(size.Height)))
	return tools.ImageSize{
		Width:  max(1, jsRound(float64(size.Width)*scale)),
		Height: max(1, jsRound(float64(size.Height)*scale)),
	}
}

// EncodeToFit encodes encoder's upright image (originally from, starting at first) into the first encoding whose
// base64 length fits maxBytes, shrinking by 3/4 each round down to 1x1. Returns (nil, nil) if none fits or an
// encoder reports an image encoding error; returns ctx.Err() if ctx cancels.
func EncodeToFit(ctx context.Context, encoder ImageEncoder, from, first tools.ImageSize, mimeType string, maxBytes int) (*tools.PreparedImage, error) {
	jpegFirst := mimeType == "image/jpeg"
	size := first
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if size != first {
			encoder.Shrink(size)
		}
		encoded, err := encodeWithinEncoder(ctx, encoder, maxBytes, jpegFirst)
		if err != nil {
			return nil, err
		}
		if encoded != nil {
			if encoded.MimeType != mimeType {
				encoded.ConvertedFrom = mimeType
			}
			if size.Width != from.Width || size.Height != from.Height {
				encoded.Resized = &tools.ImageResize{From: from, To: size}
			}
			return encoded, nil
		}
		if size.Width == 1 && size.Height == 1 {
			return nil, nil
		}
		//portlint:allow numbers Math.floor of a positive finite size (encode.ts:75-77): truncation is the floor and fits an int
		size = tools.ImageSize{Width: max(1, int(float64(size.Width)*0.75)), Height: max(1, int(float64(size.Height)*0.75))}
	}
}

func encodeWithinEncoder(ctx context.Context, encoder ImageEncoder, maxBytes int, jpegFirst bool) (*tools.PreparedImage, error) {
	type candidate struct {
		mimeType string
		encode   func() ([]byte, error)
	}
	pngCandidate := candidate{"image/png", encoder.PNG}
	jpegs := make([]candidate, 0, len(jpegQualities))
	for _, quality := range jpegQualities {
		q := uint8(quality)
		jpegs = append(jpegs, candidate{"image/jpeg", func() ([]byte, error) { return encoder.JPEG(q) }})
	}
	order := slices.Concat([]candidate{pngCandidate}, jpegs)
	if jpegFirst {
		order = slices.Concat(jpegs, []candidate{pngCandidate})
	}
	for _, c := range order {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		encoded, err := c.encode()
		if err != nil {
			return nil, err
		}
		if encoded != nil && tools.Base64Length(int64(len(encoded))) <= int64(maxBytes) {
			return &tools.PreparedImage{Data: base64.StdEncoding.EncodeToString(encoded), MimeType: c.mimeType}, nil
		}
	}
	return nil, nil
}
