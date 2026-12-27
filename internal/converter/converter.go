// Package converter wraps bimg (libvips) for image transformation.
// The semaphore inside BimgConverter limits concurrent libvips operations
// to CONVERT_CONCURRENCY (default: NumCPU).
package converter

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/h2non/bimg"
	"github.com/highemerly/media-delivery/internal/format"
	"github.com/highemerly/media-delivery/internal/imageinfo"
	"github.com/highemerly/media-delivery/internal/metrics"
	"github.com/highemerly/media-delivery/internal/variant"
)

// Request is an image conversion request.
type Request struct {
	Data    []byte
	Variant variant.Variant
	// Format specifies the desired output format.
	// AVIF is supported only for emoji, avatar, and preview variants;
	// other variants ignore this field and use their fixed output format.
	Format format.OutputFormat
	// NoAnimation forces a still image even for an animated source.
	// Set from ?static on the emoji/avatar variants; other variants always
	// produce a still image and ignore this field.
	NoAnimation bool
}

// Result is the output of a conversion.
type Result struct {
	Data        []byte
	ContentType string
}

// Converter converts images.
type Converter interface {
	Convert(ctx context.Context, req Request) (*Result, error)
}

// Config holds BimgConverter settings.
type Config struct {
	Concurrency    int
	WebPQuality    int
	PNGCompression int
	AnimQuality    int
	AVIFQuality    int
	AVIFSpeed      int
	// AnimMaxSize caps the size of an animated source that emoji/avatar will
	// pass through unchanged. Larger animations are flattened to a still image
	// instead, so a huge GIF never gets re-served as an avatar.
	AnimMaxSize int64
	// MaxPixels caps width*height of an input that is decoded for
	// conversion, so a small file declaring huge dimensions (a decompression
	// bomb) is rejected before libvips allocates memory for it.
	// 0 disables the check.
	MaxPixels int64
}

// ErrUnsupportedInput is returned when the input is not one of the formats
// accepted for conversion (see allowedInputTypes).
var ErrUnsupportedInput = errors.New("converter: unsupported input format")

// UnsupportedInputError carries the format detected by bimg, independently
// of any Content-Type or other values supplied by the origin.
type UnsupportedInputError struct {
	t bimg.ImageType
}

func (e *UnsupportedInputError) Unwrap() error     { return ErrUnsupportedInput }
func (e *UnsupportedInputError) InputType() string { return bimg.ImageTypeName(e.t) }
func (e *UnsupportedInputError) Error() string {
	return ErrUnsupportedInput.Error() + ": " + e.InputType()
}

// ErrTooManyPixels is returned when the input exceeds Config.MaxPixels.
var ErrTooManyPixels = errors.New("converter: input exceeds the pixel limit")

// allowedInputTypes are the only formats handed to libvips for decoding.
//
// The origin's Content-Type is only checked for an image/ prefix, and bimg
// picks the libvips loader from the magic bytes, so without this list an
// origin could label a PDF, TIFF or any ImageMagick-readable file as
// image/png and have it parsed by poppler, libtiff or ImageMagick (the
// Debian libvips42 package links all of them). Only the formats Misskey
// itself converts are accepted. SVG is kept for custom emoji even though
// libvips classes svgload as untrusted (VIPS_BLOCK_UNTRUSTED would block it).
var allowedInputTypes = map[bimg.ImageType]bool{
	bimg.JPEG: true,
	bimg.PNG:  true,
	bimg.GIF:  true,
	bimg.WEBP: true,
	bimg.HEIF: true,
	bimg.AVIF: true,
	bimg.SVG:  true,
}

// BimgConverter uses libvips via bimg for image processing.
type BimgConverter struct {
	sem *semaphore
	cfg Config

	WaitTime, WorkTime metrics.Duration
	variants           variantTimings
}

// New initialises libvips and returns a BimgConverter.
// Caller must call Shutdown() on program exit.
func New(cfg Config) *BimgConverter {
	bimg.Initialize()
	// Disable libvips internal cache — we cache at L1/L2, not inside the library.
	bimg.VipsCacheSetMax(0)
	bimg.VipsCacheSetMaxMem(0)

	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 1
	}

	return &BimgConverter{
		sem: newSemaphore(cfg.Concurrency),
		cfg: cfg,
	}
}

// Shutdown releases libvips resources.
func Shutdown() {
	bimg.Shutdown()
}

func (c *BimgConverter) Convert(ctx context.Context, req Request) (*Result, error) {
	start := time.Now()
	err := c.sem.Acquire(ctx)
	c.WaitTime.Observe(time.Since(start))
	if err != nil {
		return nil, fmt.Errorf("converter: semaphore: %w", err)
	}
	acquired := time.Now()
	defer func() {
		elapsed := time.Since(acquired)
		c.sem.Release()
		c.WorkTime.Observe(elapsed)
		c.variants.observe(req.Variant, elapsed)
	}()

	// Variants that serve the original bytes never decode them.
	switch req.Variant {
	case variant.Raw:
		// No conversion: return original data with detected MIME type.
		return passthrough(req.Data), nil
	case variant.Emoji, variant.Avatar:
		if c.keepAnimation(req) {
			return passthrough(req.Data), nil
		}
	}

	size, err := c.checkInput(req)
	if err != nil {
		return nil, err
	}

	switch req.Variant {
	case variant.Badge:
		return c.convertPNG(req.Data, 96, 96)

	case variant.Emoji:
		return c.convertToFormat(req.Data, size, maxResizeWidth, emojiHeight, req.Format)

	case variant.Avatar:
		return c.convertToFormat(req.Data, size, maxResizeWidth, avatarHeight, req.Format)

	case variant.Preview:
		return c.convertToFormat(req.Data, size, 200, 200, req.Format)

	case variant.Static:
		return c.convertStatic(req.Data, size)

	case variant.OGP:
		return c.convertOGP(req.Data, size)

	default:
		return nil, fmt.Errorf("converter: unknown variant %v", req.Variant)
	}
}

// checkInput rejects inputs that must not reach a libvips decoder: formats
// outside allowedInputTypes, and images larger than MaxPixels. Reading the
// size opens the image via libvips, so keep the dimensions for resizing.
func (c *BimgConverter) checkInput(req Request) (bimg.ImageSize, error) {
	t := bimg.DetermineImageType(req.Data)
	if !allowedInputTypes[t] {
		return bimg.ImageSize{}, &UnsupportedInputError{t: t}
	}
	// Badges have a fixed output size independent of the input dimensions.
	if c.cfg.MaxPixels <= 0 && req.Variant == variant.Badge {
		return bimg.ImageSize{}, nil
	}
	size, err := bimg.NewImage(req.Data).Size()
	if err != nil {
		return bimg.ImageSize{}, fmt.Errorf("converter: get size: %w", err)
	}
	if px := int64(size.Width) * int64(size.Height); c.cfg.MaxPixels > 0 && px > c.cfg.MaxPixels {
		return bimg.ImageSize{}, fmt.Errorf("%w: %dx%d", ErrTooManyPixels, size.Width, size.Height)
	}
	return size, nil
}

// keepAnimation reports whether an emoji/avatar request must be served as the
// unmodified original instead of being converted.
//
// libvips decodes only the first frame of any animated source (bimg never
// passes n=-1 to the loaders, and pngload cannot read APNG frames at all), so
// converting would silently turn an animated custom emoji or avatar into a
// still image. Passing the original through preserves the animation — the same
// thing Misskey's media-proxy does for emoji/avatar. ?static=1 opts out, and
// sources larger than AnimMaxSize fall back to conversion.
func (c *BimgConverter) keepAnimation(req Request) bool {
	if req.NoAnimation {
		return false
	}
	if c.cfg.AnimMaxSize > 0 && int64(len(req.Data)) > c.cfg.AnimMaxSize {
		return false
	}
	return imageinfo.IsAnimated(req.Data)
}

// passthrough returns the input unchanged with its detected MIME type.
func passthrough(data []byte) *Result {
	mime := bimg.DetermineImageTypeName(data)
	if mime == "" {
		return &Result{Data: data, ContentType: "application/octet-stream"}
	}
	return &Result{Data: data, ContentType: "image/" + mime}
}

// staticMaxDimension caps the long edge of a static thumbnail. Misskey uses
// static.webp as the thumbnail URL of remote files and draws it at up to ~740
// CSS px (≈1480 device px on a 2x screen), so 2048 keeps every pixel it can use
// without serving the full original: a 4000x800 photo becomes 2048x410 instead
// of a ~850 KiB 4000x800 WebP. It is also the cap media-proxy-rs used
// (max_pixels: 2048). Smaller images are not enlarged.
const staticMaxDimension = 2048

// convertStatic extracts the first frame of an animated image (GIF/WebP)
// and returns it as a static WebP, capped at staticMaxDimension.
// Strategy: write as WEBP with quality settings; libvips collapses animated
// sources to a single frame when the target format doesn't support animation
// (WEBP save in non-animated mode). For GIF we strip via a first-pass resize.
func (c *BimgConverter) convertStatic(data []byte, size bimg.ImageSize) (*Result, error) {
	// First convert to PNG (lossless, single frame) and shrink in the same
	// pass. This forces libvips to flatten animation, and doing the shrink
	// here keeps a huge source from becoming a huge intermediate PNG.
	// This lossless PNG only lives until the WebP encoder reads it. Prefer
	// fast deflation to saving a few bytes while holding a conversion slot.
	opts := bimg.Options{Type: bimg.PNG, Compression: 1}
	setResize(&opts, size, staticMaxDimension, staticMaxDimension)
	intermediate, err := bimg.NewImage(data).Process(opts)
	if err != nil {
		// Fallback: try direct WebP conversion.
		opts.Compression = 0
		return c.convertWebP(data, opts)
	}
	// The intermediate PNG already has the target dimensions.
	return c.convertWebP(intermediate, bimg.Options{})
}

// Emoji and avatar geometry follows Misskey's media proxy (and media-proxy-rs):
// the height is capped and the width follows the aspect ratio. Fitting into a
// square box instead would shrink the long edge of a wide image — a 4000x800
// custom emoji came out 128x25 where Misskey returns 640x128 — and the client
// then drew it wider than the 128px we had, which looked blurry on high-DPI
// screens. Small images are never enlarged (see fitDimensions).
const (
	emojiHeight  = 128
	avatarHeight = 320

	// maxResizeWidth is only a guard against absurd inputs (media-proxy-rs
	// used the same 16383 as its WEBP_MAX_DIMENSION; libvips refuses wider
	// images anyway). A wide emoji keeps its real width up to this.
	maxResizeWidth = 16383
)

func (c *BimgConverter) convertToFormat(data []byte, size bimg.ImageSize, maxW, maxH int, f format.OutputFormat) (*Result, error) {
	var opts bimg.Options
	setResize(&opts, size, maxW, maxH)
	if f != format.AVIF {
		return c.convertWebP(data, opts)
	}

	opts.Type = bimg.AVIF
	opts.Quality = c.cfg.AVIFQuality
	opts.Speed = c.cfg.AVIFSpeed
	out, err := bimg.NewImage(data).Process(opts)
	if err != nil {
		return nil, fmt.Errorf("converter: avif: %w", err)
	}
	return &Result{Data: out, ContentType: "image/avif"}, nil
}

func (c *BimgConverter) convertWebP(data []byte, opts bimg.Options) (*Result, error) {
	opts.Type = bimg.WEBP
	opts.Quality = c.cfg.WebPQuality
	out, err := bimg.NewImage(data).Process(opts)
	if err != nil {
		return nil, fmt.Errorf("converter: webp: %w", err)
	}
	return &Result{Data: out, ContentType: "image/webp"}, nil
}

// OGP card preset limits.
// Width is capped at ogpMaxWidth (X displays cards at ~500–600px, so a 1200px
// source stays crisp without needing more). Height is capped at ogpMaxHeight to
// keep extreme portraits within X's 4096px-per-side limit. Aspect ratio is
// preserved, cropping is never applied, and images smaller than the caps are not
// upscaled (only re-encoded to WebP).
const (
	ogpMaxWidth  = 1200
	ogpMaxHeight = 4096
)

// convertOGP produces an OG card WebP: width ≤ ogpMaxWidth, aspect ratio
// preserved, no crop, no upscale, EXIF/metadata stripped. AVIF/other inputs are
// decoded and re-encoded to WebP so X (Twitter) can render the OG card image.
func (c *BimgConverter) convertOGP(data []byte, size bimg.ImageSize) (*Result, error) {
	opts := bimg.Options{
		Type:          bimg.WEBP,
		Quality:       c.cfg.WebPQuality,
		StripMetadata: true,
	}
	setResize(&opts, size, ogpMaxWidth, ogpMaxHeight)
	out, err := bimg.NewImage(data).Process(opts)
	if err != nil {
		return nil, fmt.Errorf("converter: ogp: %w", err)
	}
	return &Result{Data: out, ContentType: "image/webp"}, nil
}

func (c *BimgConverter) convertPNG(data []byte, w, h int) (*Result, error) {
	opts := bimg.Options{
		Type:        bimg.PNG,
		Width:       w,
		Height:      h,
		Compression: c.cfg.PNGCompression,
		Embed:       true,
	}
	out, err := bimg.NewImage(data).Process(opts)
	if err != nil {
		return nil, fmt.Errorf("converter: png: %w", err)
	}
	return &Result{Data: out, ContentType: "image/png"}, nil
}

// setResize applies the output size only when the image actually has to
// change. Passing Width/Height equal to the source makes bimg take its Force
// path, which resamples the image through vips_affine(1, 1) for nothing; an
// emoji that already fits is only re-encoded now.
func setResize(opts *bimg.Options, size bimg.ImageSize, maxW, maxH int) {
	w, h := fitDimensions(size.Width, size.Height, maxW, maxH)
	if w == size.Width && h == size.Height {
		return
	}
	opts.Width, opts.Height = w, h
	opts.Embed = false
}

// fitDimensions scales (srcW, srcH) so that it fits within (maxW, maxH)
// while preserving aspect ratio. Returns the output dimensions.
// If the image already fits, returns the original dimensions (no enlargement).
func fitDimensions(srcW, srcH, maxW, maxH int) (int, int) {
	if maxW == 0 && maxH == 0 {
		return srcW, srcH
	}
	if srcW <= maxW && srcH <= maxH {
		return srcW, srcH
	}
	ratioW := float64(maxW) / float64(srcW)
	ratioH := float64(maxH) / float64(srcH)
	ratio := ratioW
	if ratioH < ratioW {
		ratio = ratioH
	}
	return max(1, int(float64(srcW)*ratio)), max(1, int(float64(srcH)*ratio))
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
