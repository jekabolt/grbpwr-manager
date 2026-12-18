package taskog

import (
	"bytes"
	_ "embed"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/image/font"
	"golang.org/x/image/font/opentype"
	"golang.org/x/image/math/fixed"
)

// The brand face of the admin (FeatureMono, the same files the client ships). It covers Latin and
// Cyrillic, which is what board names and task titles are written in.
var (
	//go:embed fonts/FeatureMono-Regular.ttf
	regularTTF []byte
	//go:embed fonts/FeatureMono-Bold.ttf
	boldTTF []byte

	fontsOnce          sync.Once
	regularFont, boldF *opentype.Font
	fontsErr           error
)

func loadFonts() error {
	fontsOnce.Do(func() {
		if regularFont, fontsErr = opentype.Parse(regularTTF); fontsErr != nil {
			fontsErr = fmt.Errorf("taskog: regular font: %w", fontsErr)
			return
		}
		if boldF, fontsErr = opentype.Parse(boldTTF); fontsErr != nil {
			fontsErr = fmt.Errorf("taskog: bold font: %w", fontsErr)
		}
	})
	return fontsErr
}

// Card size: the 1.91:1 picture every messenger shows large (og:image 1200×630).
const (
	cardW = 1200
	cardH = 630

	padX      = 72
	textRight = cardW - padX
	textWidth = textRight - padX
	maxLines  = 3
)

var (
	colInk   = color.RGBA{0x00, 0x00, 0x00, 0xff}
	colWhite = color.RGBA{0xff, 0xff, 0xff, 0xff}
	colLabel = color.RGBA{0x66, 0x66, 0x66, 0xff}
	colEdge  = color.RGBA{0xcc, 0xcc, 0xcc, 0xff}
	colRed   = color.RGBA{0xff, 0x00, 0x00, 0xff}
	colBlue  = color.RGBA{0x23, 0x23, 0xff, 0xff}
	colPurp  = color.RGBA{0x31, 0x1e, 0xee, 0xff}
	colGreen = color.RGBA{0x0f, 0x7a, 0x34, 0xff}
)

// card is everything the picture draws. Generic (no task) draws the plain lekalo card.
type card struct {
	Generic     bool
	Ticker      string
	Title       string
	Board       string
	Status      string
	StatusColor color.RGBA
	Due         string
	Overdue     bool
}

func newFace(f *opentype.Font, size float64) (font.Face, error) {
	return opentype.NewFace(f, &opentype.FaceOptions{Size: size, DPI: 72, Hinting: font.HintingFull})
}

func fill(img draw.Image, r image.Rectangle, c color.Color) {
	draw.Draw(img, r, image.NewUniform(c), image.Point{}, draw.Src)
}

func text(img draw.Image, face font.Face, c color.Color, x, baseline int, s string) {
	d := font.Drawer{Dst: img, Src: image.NewUniform(c), Face: face, Dot: fixed.P(x, baseline)}
	d.DrawString(s)
}

func width(face font.Face, s string) int { return font.MeasureString(face, s).Ceil() }

// fit cuts s to at most w pixels, ending it with "…" when anything was cut.
func fit(face font.Face, s string, w int) string {
	if width(face, s) <= w {
		return s
	}
	r := []rune(s)
	for len(r) > 0 {
		r = r[:len(r)-1]
		cand := strings.TrimRight(string(r), " ") + "…"
		if width(face, cand) <= w {
			return cand
		}
	}
	return "…"
}

// wrap breaks s into at most maxLines lines of at most w pixels: by words, a word longer than a line
// by characters; the last line ends with "…" when text is left over.
func wrap(face font.Face, s string, w, maxLines int) []string {
	words := strings.Fields(s)
	var lines []string
	cur := ""
	flush := func() {
		lines = append(lines, cur)
		cur = ""
	}
	for i := 0; i < len(words); i++ {
		word := words[i]
		cand := word
		if cur != "" {
			cand = cur + " " + word
		}
		if width(face, cand) <= w {
			cur = cand
			continue
		}
		if cur != "" {
			flush()
			if len(lines) == maxLines {
				break
			}
			i-- // retry the word on a fresh line
			continue
		}
		// A single word wider than the line: split it by characters.
		r := []rune(word)
		n := len(r)
		for n > 1 && width(face, string(r[:n])) > w {
			n--
		}
		cur = string(r[:n])
		flush()
		if len(lines) == maxLines {
			break
		}
		if n < len(r) {
			words[i] = string(r[n:])
			i--
		}
	}
	if cur != "" && len(lines) < maxLines {
		flush()
	}
	used := 0
	for _, l := range lines {
		used += utf8.RuneCountInString(strings.ReplaceAll(l, " ", ""))
	}
	if used < utf8.RuneCountInString(strings.ReplaceAll(s, " ", "")) && len(lines) > 0 {
		last := len(lines) - 1
		r := []rune(strings.TrimRight(lines[last], " "))
		for len(r) > 0 && width(face, string(r)+"…") > w {
			r = r[:len(r)-1]
		}
		lines[last] = strings.TrimRight(string(r), " ") + "…"
	}
	return lines
}

// render draws the card as a PNG.
func render(c card) ([]byte, error) {
	if err := loadFonts(); err != nil {
		return nil, err
	}
	img := image.NewRGBA(image.Rect(0, 0, cardW, cardH))
	fill(img, img.Bounds(), colWhite)
	// Frame.
	const b = 6
	fill(img, image.Rect(0, 0, cardW, b), colInk)
	fill(img, image.Rect(0, cardH-b, cardW, cardH), colInk)
	fill(img, image.Rect(0, 0, b, cardH), colInk)
	fill(img, image.Rect(cardW-b, 0, cardW, cardH), colInk)

	if c.Generic {
		big, err := newFace(regularFont, 150)
		if err != nil {
			return nil, err
		}
		defer big.Close()
		text(img, big, colInk, padX, 380, "lekalo")
		fill(img, image.Rect(padX, 428, textRight, 432), colInk)
		return encode(img)
	}

	head, err := newFace(regularFont, 40)
	if err != nil {
		return nil, err
	}
	defer head.Close()
	headBold, err := newFace(boldF, 40)
	if err != nil {
		return nil, err
	}
	defer headBold.Close()
	title, err := newFace(regularFont, 76)
	if err != nil {
		return nil, err
	}
	defer title.Close()
	foot, err := newFace(regularFont, 36)
	if err != nil {
		return nil, err
	}
	defer foot.Close()
	footBold, err := newFace(boldF, 36)
	if err != nil {
		return nil, err
	}
	defer footBold.Close()

	// Top row: ticker left, wordmark right, a rule under them.
	brand := "lekalo"
	text(img, head, colInk, textRight-width(head, brand), 130, brand)
	if c.Ticker != "" {
		text(img, headBold, colInk, padX, 130, fit(headBold, c.Ticker, textWidth-width(head, brand)-40))
	}
	fill(img, image.Rect(padX, 158, textRight, 161), colInk)

	// Title, up to three lines.
	for i, line := range wrap(title, c.Title, textWidth, maxLines) {
		text(img, title, colInk, padX, 270+i*92, line)
	}

	// Bottom row: board, status pill, due date right.
	fill(img, image.Rect(padX, 499, textRight, 502), colEdge)
	const base = 566
	due := ""
	if c.Due != "" {
		due = "due " + c.Due
	}
	dueW := 0
	if due != "" {
		dueW = width(footBold, due)
		dueCol := color.Color(colInk)
		if c.Overdue {
			dueCol = colRed
		}
		text(img, footBold, dueCol, textRight-dueW, base, due)
	}
	const pillPad, gap = 22, 32
	pillW := 0
	if c.Status != "" {
		pillW = width(foot, c.Status) + 2*pillPad
	}
	room := textWidth - dueW - gap
	if pillW > 0 {
		room -= pillW + gap
	}
	x := padX
	if c.Board != "" && room > 0 {
		board := fit(foot, c.Board, room)
		text(img, foot, colLabel, x, base, board)
		x += width(foot, board) + gap
	}
	if pillW > 0 {
		fill(img, image.Rect(x, base-38, x+pillW, base+16), c.StatusColor)
		text(img, foot, colWhite, x+pillPad, base, c.Status)
	}
	return encode(img)
}

func encode(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestCompression}
	if err := enc.Encode(&buf, img); err != nil {
		return nil, fmt.Errorf("taskog: encode png: %w", err)
	}
	return buf.Bytes(), nil
}
