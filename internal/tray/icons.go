package tray

import (
	"image"
	"image/color"
	"math"

	"github.com/ronoaldo/driveway/internal/model"
)

// Official driveway KDE Breeze + Go minimalist color palette.
var (
	// ColorBrandBlue is the primary KDE Breeze / driveway brand blue (#1D99F3).
	ColorBrandBlue = color.NRGBA{R: 0x1D, G: 0x99, B: 0xF3, A: 0xFF}
	// ColorBrandCyan is the Go-inspired cyan accent (#00ADD8).
	ColorBrandCyan = color.NRGBA{R: 0x00, G: 0xAD, B: 0xD8, A: 0xFF}
	// ColorStateIdle is the green badge color for synchronized state (#27AE60).
	ColorStateIdle = color.NRGBA{R: 0x27, G: 0xAE, B: 0x60, A: 0xFF}
	// ColorStatePaused is the gray badge color for paused state (#7F8C8D).
	ColorStatePaused = color.NRGBA{R: 0x7F, G: 0x8C, B: 0x8D, A: 0xFF}
	// ColorStateWarning is the amber badge color for warnings/conflicts (#F39C12).
	ColorStateWarning = color.NRGBA{R: 0xF3, G: 0x9C, B: 0x12, A: 0xFF}
	// ColorStateError is the red badge color for error/unauthenticated state (#E74C3C).
	ColorStateError = color.NRGBA{R: 0xE7, G: 0x4C, B: 0x3C, A: 0xFF}

	colorBadgeBorder = color.NRGBA{R: 0x16, G: 0x20, B: 0x2A, A: 0xFF}
	colorPureWhite   = color.NRGBA{R: 0xFF, G: 0xFF, B: 0xFF, A: 0xFF}
)

// IconPixmap represents a D-Bus StatusNotifierItem pixmap matching signature (iiay).
// Pixel data is stored in network byte order (big-endian ARGB32: A, R, G, B).
type IconPixmap struct {
	Width  int32
	Height int32
	Data   []byte
}

// StateIconPixmaps returns the standard 22x22 and 48x48 KDE Plasma tray pixmaps for state.
func StateIconPixmaps(state model.SyncState) []IconPixmap {
	return []IconPixmap{
		RenderStateIcon(state, 22),
		RenderStateIcon(state, 48),
	}
}

// StateBadgeColor returns the official corner status badge color for state.
func StateBadgeColor(state model.SyncState) color.NRGBA {
	switch state {
	case model.StateIdle:
		return ColorStateIdle
	case model.StateSyncing:
		return ColorBrandBlue
	case model.StatePaused:
		return ColorStatePaused
	case model.StateUnauth, model.StateError:
		return ColorStateError
	default:
		return ColorStatePaused
	}
}

// WarningBadgeColor returns the official warning/conflict badge color (#F39C12).
func WarningBadgeColor() color.NRGBA {
	return ColorStateWarning
}

// RenderStateIcon renders a 4x4 supersampled anti-aliased driveway status icon of size x size pixels
// encoded as big-endian ARGB32 per the org.kde.StatusNotifierItem specification.
func RenderStateIcon(state model.SyncState, size int) IconPixmap {
	if size <= 0 {
		return IconPixmap{}
	}

	img := image.NewNRGBA(image.Rect(0, 0, size, size))

	const samples = 4
	const invSamples = 1.0 / float64(samples)
	const invSamplesSq = 1.0 / float64(samples*samples)

	for py := 0; py < size; py++ {
		for px := 0; px < size; px++ {
			var accR, accG, accB, accA float64

			for sy := 0; sy < samples; sy++ {
				ny := ((float64(py)+(float64(sy)+0.5)*invSamples)/float64(size))*2.0 - 1.0
				for sx := 0; sx < samples; sx++ {
					nx := ((float64(px)+(float64(sx)+0.5)*invSamples)/float64(size))*2.0 - 1.0

					r, g, b, a := sampleStateIcon(state, nx, ny)
					// Accumulate premultiplied for accurate subpixel anti-aliasing.
					accR += r * a
					accG += g * a
					accB += b * a
					accA += a
				}
			}

			avgA := accA * invSamplesSq
			var outR, outG, outB, outA uint8
			if avgA > 0 {
				outA = clampByte(avgA * 255.0)
				outR = clampByte((accR * invSamplesSq / avgA) * 255.0)
				outG = clampByte((accG * invSamplesSq / avgA) * 255.0)
				outB = clampByte((accB * invSamplesSq / avgA) * 255.0)
			}

			img.SetNRGBA(px, py, color.NRGBA{R: outR, G: outG, B: outB, A: outA})
		}
	}

	return nrgbaToARGB32(img)
}

func sampleStateIcon(state model.SyncState, x, y float64) (r, g, b, a float64) {
	// 1. Corner status indicator badge (bottom-right) takes visual priority.
	const (
		badgeCX     = 0.54
		badgeCY     = 0.54
		badgeOuterR = 0.34
		badgeInnerR = 0.25
		badgeRingR  = 0.275
		badgeCoreR  = 0.205
	)
	badgeDist := math.Hypot(x-badgeCX, y-badgeCY)
	if badgeDist <= badgeOuterR {
		c := colorBadgeBorder
		switch state {
		case model.StateSyncing:
			if badgeDist <= badgeCoreR {
				c = ColorBrandBlue
			} else if badgeDist <= badgeRingR {
				c = ColorBrandCyan
			}
		case model.StateUnauth:
			if badgeDist <= badgeCoreR {
				c = ColorStateError
			} else if badgeDist <= badgeRingR {
				c = ColorStateWarning
			}
		default:
			if badgeDist <= badgeInnerR {
				c = StateBadgeColor(state)
			}
		}
		return rgbaFloat(c)
	}

	// 2. Base icon shape: soft rounded hexagon in #1D99F3 with subtle #00ADD8 rim accent.
	const (
		hexCX      = -0.05
		hexCY      = -0.03
		hexRadius  = 0.72
		hexCornerR = 0.14
		hexRimW    = 0.065
	)
	hexSDF := roundedHexagonSDF(x-hexCX, y-hexCY, hexRadius, hexCornerR)
	if hexSDF > 0 {
		return 0, 0, 0, 0
	}

	// 3. Two subtle, crisp white bidirectional sync arrows inside the hexagon.
	if inBidirectionalArrows(x, y) {
		return rgbaFloat(colorPureWhite)
	}

	if hexSDF > -hexRimW {
		return rgbaFloat(ColorBrandCyan)
	}
	return rgbaFloat(ColorBrandBlue)
}

// inBidirectionalArrows draws two clean parallel vertical arrows (↑ on left, ↓ on right)
// centered inside the base hexagon, sized to remain crisp at 22x22px.
func inBidirectionalArrows(x, y float64) bool {
	const shaftRadius = 0.060

	// Left upward arrow (↑) around x = -0.22.
	if distSegment(x, y, -0.22, 0.23, -0.22, -0.18) <= shaftRadius {
		return true
	}
	if pointInTriangle(x, y, -0.22, -0.35, -0.38, -0.11, -0.06, -0.11) {
		return true
	}

	// Right downward arrow (↓) around x = +0.12.
	if distSegment(x, y, 0.12, -0.27, 0.12, 0.14) <= shaftRadius {
		return true
	}
	if pointInTriangle(x, y, 0.12, 0.31, -0.04, 0.07, 0.28, 0.07) {
		return true
	}

	return false
}

// roundedHexagonSDF returns the signed distance to a pointy-top regular hexagon
// with the given inradius and corner rounding radius. Negative values are inside.
func roundedHexagonSDF(x, y, inradius, cornerR float64) float64 {
	const (
		kx = -0.8660254037844386 // -sqrt(3)/2
		ky = 0.5
		kz = 0.5773502691896258 // 1/sqrt(3)
	)
	r := inradius - cornerR
	px := math.Abs(x)
	py := math.Abs(y)

	d := 2.0 * math.Min(kx*px+ky*py, 0.0)
	px -= d * kx
	py -= d * ky

	limit := kz * r
	if px < -limit {
		px = -limit
	} else if px > limit {
		px = limit
	}
	py -= r

	return math.Hypot(px, py)*math.Copysign(1.0, py) - cornerR
}

func rgbaFloat(c color.NRGBA) (r, g, b, a float64) {
	return float64(c.R) / 255.0, float64(c.G) / 255.0, float64(c.B) / 255.0, float64(c.A) / 255.0
}

func distSegment(px, py, ax, ay, bx, by float64) float64 {
	dx, dy := bx-ax, by-ay
	lenSq := dx*dx + dy*dy
	if lenSq == 0 {
		return math.Hypot(px-ax, py-ay)
	}
	t := ((px-ax)*dx + (py-ay)*dy) / lenSq
	if t < 0 {
		t = 0
	} else if t > 1 {
		t = 1
	}
	cx, cy := ax+t*dx, ay+t*dy
	return math.Hypot(px-cx, py-cy)
}

func pointInTriangle(px, py, ax, ay, bx, by, cx, cy float64) bool {
	d1 := cross2D(px, py, ax, ay, bx, by)
	d2 := cross2D(px, py, bx, by, cx, cy)
	d3 := cross2D(px, py, cx, cy, ax, ay)
	hasNeg := (d1 < 0) || (d2 < 0) || (d3 < 0)
	hasPos := (d1 > 0) || (d2 > 0) || (d3 > 0)
	return !(hasNeg && hasPos)
}

func cross2D(px, py, ax, ay, bx, by float64) float64 {
	return (px-bx)*(ay-by) - (ax-bx)*(py-by)
}

func clampByte(v float64) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(math.Round(v))
}

func nrgbaToARGB32(img *image.NRGBA) IconPixmap {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	data := make([]byte, w*h*4)

	dst := 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			off := img.PixOffset(x, y)
			r := img.Pix[off]
			g := img.Pix[off+1]
			bl := img.Pix[off+2]
			a := img.Pix[off+3]

			// Network byte order (big-endian) ARGB32: A, R, G, B.
			data[dst] = a
			data[dst+1] = r
			data[dst+2] = g
			data[dst+3] = bl
			dst += 4
		}
	}

	return IconPixmap{
		Width:  int32(w),
		Height: int32(h),
		Data:   data,
	}
}
