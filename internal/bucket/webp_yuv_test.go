package bucket

import (
	"bytes"
	"image"
	"image/color"
	"testing"

	"github.com/kolesa-team/go-webp/webp"
)

// TestWebpSourceYCbCrKeepsColours encodes flat colour fields through the YUV path (the one every JPEG
// upload takes) and checks the decoded colours: a wrong range conversion shows up as crushed blacks,
// clipped whites or tinted greys, which "webp.Decode returned a picture" would never catch. Decoded
// with libwebp, as browsers do: x/image/webp reads WebP as full-range and would hide the very bug.
func TestWebpSourceYCbCrKeepsColours(t *testing.T) {
	fields := []color.RGBA{
		{0, 0, 0, 255}, {255, 255, 255, 255}, {128, 128, 128, 255},
		{200, 30, 40, 255}, {30, 160, 60, 255}, {40, 60, 210, 255},
	}
	const side = 64
	src := image.NewYCbCr(image.Rect(0, 0, side*len(fields), side), image.YCbCrSubsampleRatio420)
	for i, c := range fields {
		y, cb, cr := color.RGBToYCbCr(c.R, c.G, c.B)
		for py := 0; py < side; py++ {
			for px := i * side; px < (i+1)*side; px++ {
				src.Y[src.YOffset(px, py)] = y
				src.Cb[src.COffset(px, py)] = cb
				src.Cr[src.COffset(px, py)] = cr
			}
		}
	}

	s := newWebpSource(src)
	if s.planes == nil {
		t.Fatal("YCbCr source did not take the YUV path")
	}
	for _, quality := range []int{100, 60} {
		var buf bytes.Buffer
		if err := s.encode(&buf, quality); err != nil {
			t.Fatalf("q%d encode: %v", quality, err)
		}
		got, err := webp.Decode(bytes.NewReader(buf.Bytes()), nil)
		if err != nil {
			t.Fatalf("q%d decode: %v", quality, err)
		}
		if got.Bounds() != src.Bounds() {
			t.Fatalf("q%d bounds %v, want %v", quality, got.Bounds(), src.Bounds())
		}
		for i, want := range fields {
			// Centre of the field, away from chroma bleeding at the borders.
			r, g, b, _ := got.At(i*side+side/2, side/2).RGBA()
			for ch, pair := range [][2]int{{int(r >> 8), int(want.R)}, {int(g >> 8), int(want.G)}, {int(b >> 8), int(want.B)}} {
				if d := pair[0] - pair[1]; d < -6 || d > 6 {
					t.Errorf("q%d field %v channel %d: got %d", quality, want, ch, pair[0])
				}
			}
		}
	}
}
