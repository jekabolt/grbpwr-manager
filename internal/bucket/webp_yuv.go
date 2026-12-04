package bucket

/*
#cgo linux LDFLAGS: -lwebp
#cgo darwin pkg-config: libwebp
#include <stdlib.h>
#include <webp/encode.h>

// encodeYUV420 hands libwebp the picture as the YUV 4:2:0 planes it encodes natively. The RGBA
// route (go-webp's only one) makes libwebp keep a 4-bytes-per-pixel ARGB copy AND convert it back
// to YUV, on top of the 4-bytes-per-pixel NRGBA copy Go makes for it — at 27 MP that is ~220 MB
// of copies for a picture whose decoded form is 40 MB.
static uint8_t* encodeYUV420(const uint8_t* y, const uint8_t* u, const uint8_t* v, int width,
                             int height, int y_stride, int uv_stride, float quality,
                             size_t* output_size) {
	WebPConfig config;
	WebPPicture pic;
	WebPMemoryWriter wrt;
	int ok;

	if (!WebPConfigPreset(&config, WEBP_PRESET_PHOTO, quality) || !WebPPictureInit(&pic)) {
		return NULL;
	}
	pic.use_argb = 0;
	pic.colorspace = WEBP_YUV420;
	pic.width = width;
	pic.height = height;
	pic.y = (uint8_t*)y;
	pic.u = (uint8_t*)u;
	pic.v = (uint8_t*)v;
	pic.y_stride = y_stride;
	pic.uv_stride = uv_stride;
	pic.writer = WebPMemoryWrite;
	pic.custom_ptr = &wrt;
	WebPMemoryWriterInit(&wrt);

	ok = WebPEncode(&config, &pic);
	// The planes are ours (Go memory): WebPPictureFree only releases what libwebp allocated itself.
	WebPPictureFree(&pic);
	if (!ok) {
		WebPMemoryWriterClear(&wrt);
		return NULL;
	}
	*output_size = wrt.size;
	return wrt.mem;
}
*/
import "C"

import (
	"errors"
	"image"
	"image/draw"
	"io"
	"unsafe"
)

// webpSource encodes ONE picture to WebP at any quality, built once and reused for every variant
// cut from it. Before it, each variant handed the decoded image to go-webp, which only takes NRGBA:
// at 27 MP every call made its own 108 MB NRGBA copy (through draw.Draw's slow generic path) and
// libwebp its own 108 MB ARGB copy on top. The full-size and compressed variants ran that in
// parallel — ~640 MB peak — and the beta instance (512 MB) was killed mid-request, which the
// gateway reported as a 504 after ~30 s. Through webpSource the same picture peaks at ~175 MB.
type webpSource struct {
	planes *webpPlanes  // opaque YCbCr (JPEG, lossy WebP): straight to libwebp's native YUV
	nrgba  *image.NRGBA // everything else, alpha included: one NRGBA copy, shared
}

func newWebpSource(img image.Image) webpSource {
	switch src := img.(type) {
	case *image.YCbCr:
		p := planesFromYCbCr(src)
		return webpSource{planes: &p}
	case *image.NRGBA:
		return webpSource{nrgba: src}
	default:
		b := img.Bounds()
		dst := image.NewNRGBA(b)
		draw.Draw(dst, b, img, b.Min, draw.Src)
		return webpSource{nrgba: dst}
	}
}

func (s webpSource) encode(w io.Writer, quality int) error {
	if s.planes != nil {
		return encodeWEBPPlanes(w, *s.planes, quality)
	}
	return encodeWEBP(w, s.nrgba, quality)
}

func (s webpSource) bounds() image.Rectangle {
	if s.planes != nil {
		return image.Rect(0, 0, s.planes.width, s.planes.height)
	}
	return s.nrgba.Bounds()
}

// webpPlanes is a picture as limited-range BT.601 YUV 4:2:0 — what a WebP file stores.
type webpPlanes struct {
	y, u, v          []byte
	width, height    int
	yStride, uStride int
}

// videoRangeTables maps JPEG's full-range YCbCr (JFIF: 0–255 on every channel) to the video range a
// WebP decoder assumes (Y 16–235, Cb/Cr 16–240). Passing JPEG samples through unchanged would show
// every picture with crushed blacks and clipped whites. Built per picture (512 bytes) rather than
// held in package state.
func videoRangeTables() (luma, chroma [256]byte) {
	for i := range 256 {
		luma[i] = byte((i*219+127)/255 + 16)
		c := (i - 128) * 224
		if c >= 0 {
			c = (c + 127) / 255
		} else {
			c = (c - 127) / 255
		}
		chroma[i] = byte(c + 128)
	}
	return luma, chroma
}

// planesFromYCbCr converts a decoded JPEG / lossy WebP to the encoder's planes: 1.5 bytes per
// pixel. Chroma is averaged over each 2×2 block, so 4:4:4 and 4:2:2 sources come out 4:2:0 too.
func planesFromYCbCr(src *image.YCbCr) webpPlanes {
	lumaToVideo, chromaToVideo := videoRangeTables()
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	cw, ch := (w+1)/2, (h+1)/2
	p := webpPlanes{
		y: make([]byte, w*h), u: make([]byte, cw*ch), v: make([]byte, cw*ch),
		width: w, height: h, yStride: w, uStride: cw,
	}
	for yy := range h {
		row := src.Y[src.YOffset(b.Min.X, b.Min.Y+yy):]
		dst := p.y[yy*w : (yy+1)*w]
		for xx := range dst {
			dst[xx] = lumaToVideo[row[xx]]
		}
	}
	for cy := range ch {
		y0 := b.Min.Y + 2*cy
		y1 := min(y0+1, b.Max.Y-1)
		for cx := range cw {
			x0 := b.Min.X + 2*cx
			x1 := min(x0+1, b.Max.X-1)
			o00, o01 := src.COffset(x0, y0), src.COffset(x1, y0)
			o10, o11 := src.COffset(x0, y1), src.COffset(x1, y1)
			cb := (int(src.Cb[o00]) + int(src.Cb[o01]) + int(src.Cb[o10]) + int(src.Cb[o11]) + 2) / 4
			cr := (int(src.Cr[o00]) + int(src.Cr[o01]) + int(src.Cr[o10]) + int(src.Cr[o11]) + 2) / 4
			p.u[cy*cw+cx] = chromaToVideo[cb]
			p.v[cy*cw+cx] = chromaToVideo[cr]
		}
	}
	return p
}

// encodeWEBPPlanes writes p as a lossy WebP with the same preset as encodeWEBP.
func encodeWEBPPlanes(w io.Writer, p webpPlanes, quality int) error {
	if p.width == 0 || p.height == 0 {
		return errors.New("empty picture")
	}
	var size C.size_t
	out := C.encodeYUV420(
		(*C.uint8_t)(unsafe.Pointer(&p.y[0])),
		(*C.uint8_t)(unsafe.Pointer(&p.u[0])),
		(*C.uint8_t)(unsafe.Pointer(&p.v[0])),
		C.int(p.width), C.int(p.height), C.int(p.yStride), C.int(p.uStride),
		C.float(quality), &size,
	)
	if out == nil {
		return errors.New("webp: encode failed")
	}
	defer C.WebPFree(unsafe.Pointer(out))
	_, err := w.Write(unsafe.Slice((*byte)(unsafe.Pointer(out)), int(size)))
	return err
}
