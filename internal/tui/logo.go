package tui

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"strings"
	"sync"

	"boba/assets"
)

// Reserve only the rows occupied by the artwork.
const logoWidth, logoHeight = 10, 5

const artWidth, artHeight = 8, 5

var logoRaster = sync.OnceValue(func() []string {
	img, err := png.Decode(bytes.NewReader(assets.BobaLogo))
	if err != nil {
		return nil
	}
	bounds := img.Bounds()
	if bounds.Empty() {
		return nil
	}
	// Fit the visible artwork, excluding the transparent canvas margins.
	var ink image.Rectangle
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			_, _, _, a := img.At(x, y).RGBA()
			if a != 0 {
				ink = ink.Union(image.Rect(x, y, x+1, y+1))
			}
		}
	}
	if ink.Empty() {
		return nil
	}
	// Each terminal cell is approximately twice as tall as it is wide.
	// Expand the sampling rectangle to preserve the artwork's proportions.
	w, h := ink.Dx(), ink.Dy()
	if w*2*artHeight < h*artWidth {
		w = (h*artWidth + 2*artHeight - 1) / (2 * artHeight)
	} else {
		h = (w*2*artHeight + artWidth - 1) / artWidth
	}
	left, top := (ink.Min.X+ink.Max.X-w)/2, (ink.Min.Y+ink.Max.Y-h)/2
	// A half-block cell carries two actual image samples. Nearest-neighbor
	// sampling keeps pixel edges sharp and never averages the artwork.
	sample := func(x, y int) color.NRGBA {
		px := left + (2*x+1)*w/(2*artWidth)
		py := top + (2*y+1)*h/(4*artHeight)
		if !image.Pt(px, py).In(bounds) {
			return color.NRGBA{R: 28, G: 27, B: 31, A: 255}
		}
		c := color.NRGBAModel.Convert(img.At(px, py)).(color.NRGBA)
		a := uint32(c.A)
		return color.NRGBA{
			R: uint8((uint32(c.R)*a + 28*(255-a)) / 255),
			G: uint8((uint32(c.G)*a + 27*(255-a)) / 255),
			B: uint8((uint32(c.B)*a + 31*(255-a)) / 255),
			A: 255,
		}
	}
	rows := make([]string, logoHeight)
	for y := range logoHeight {
		var row strings.Builder
		for x := range logoWidth {
			ax, ay := x-(logoWidth-artWidth)/2, y-(logoHeight-artHeight)/2
			top, bottom := color.NRGBA{R: 28, G: 27, B: 31}, color.NRGBA{R: 28, G: 27, B: 31}
			if ax >= 0 && ax < artWidth && ay >= 0 && ay < artHeight {
				top, bottom = sample(ax, 2*ay), sample(ax, 2*ay+1)
			}
			fmt.Fprintf(&row, "\x1b[38;2;%d;%d;%d;48;2;%d;%d;%dm▀", top.R, top.G, top.B, bottom.R, bottom.G, bottom.B)
		}
		rows[y] = row.String() + "\x1b[0m" + frameText + frameBG
	}
	return rows
})

func (m *model) showLogo() bool {
	return !m.settings.ASCII && m.width >= 60 && m.height >= 19 && len(logoRaster()) == logoHeight
}

// Paint text normally first, then replace a reserved run of cells with the
// raster. This keeps the frame's background-reset handling away from pixels.
func (m *model) paintLogo(row string, index int) string {
	marker := strings.Repeat("~", logoWidth)
	painted := m.paint(marker + "  " + row)
	return strings.Replace(painted, marker, logoRaster()[index], 1)
}
