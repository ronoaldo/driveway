package tray

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
	"sync"

	"github.com/ronoaldo/driveway/internal/assets"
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

var (
	baseLogoOnce sync.Once
	baseLogoImg  *image.NRGBA
)

func loadBaseLogo() *image.NRGBA {
	baseLogoOnce.Do(func() {
		decoded, err := png.Decode(bytes.NewReader(assets.DrivewayLogo128PNG))
		if err != nil {
			return
		}
		if nrgba, ok := decoded.(*image.NRGBA); ok {
			baseLogoImg = nrgba
			return
		}
		b := decoded.Bounds()
		dst := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
		for y := b.Min.Y; y < b.Max.Y; y++ {
			for x := b.Min.X; x < b.Max.X; x++ {
				dst.Set(x-b.Min.X, y-b.Min.Y, decoded.At(x, y))
			}
		}
		baseLogoImg = dst
	})
	return baseLogoImg
}

// RenderStateIcon renders a 4x4 supersampled anti-aliased driveway status icon of size x size pixels
// using the canonical project logo from internal/assets with a bottom-right status badge,
// encoded as big-endian ARGB32 per the org.kde.StatusNotifierItem specification.
func RenderStateIcon(state model.SyncState, size int) IconPixmap {
	if size <= 0 {
		return IconPixmap{}
	}

	base := loadBaseLogo()
	img := image.NewNRGBA(image.Rect(0, 0, size, size))

	const samples = 4
	const invSamples = 1.0 / float64(samples)
	const invSamplesSq = 1.0 / float64(samples*samples)

	for py := 0; py < size; py++ {
		for px := 0; px < size; px++ {
			var accR, accG, accB, accA float64

			for sy := 0; sy < samples; sy++ {
				fy := (float64(py) + (float64(sy)+0.5)*invSamples) / float64(size)
				ny := fy*2.0 - 1.0
				for sx := 0; sx < samples; sx++ {
					fx := (float64(px) + (float64(sx)+0.5)*invSamples) / float64(size)
					nx := fx*2.0 - 1.0

					r, g, b, a := sampleStateIcon(base, state, fx, fy, nx, ny)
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

func sampleStateIcon(base *image.NRGBA, state model.SyncState, fx, fy, nx, ny float64) (r, g, b, a float64) {
	// 1. Corner status indicator badge (bottom-right) takes visual priority.
	const (
		badgeCX     = 0.54
		badgeCY     = 0.54
		badgeOuterR = 0.34
		badgeInnerR = 0.25
		badgeRingR  = 0.275
		badgeCoreR  = 0.205
	)
	badgeDist := math.Hypot(nx-badgeCX, ny-badgeCY)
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

	// 2. Sample canonical project logo from internal/assets.
	return sampleBilinear(base, fx, fy)
}

func sampleBilinear(img *image.NRGBA, fx, fy float64) (r, g, b, a float64) {
	if img == nil {
		return 0, 0, 0, 0
	}
	bounds := img.Bounds()
	w := bounds.Dx()
	h := bounds.Dy()
	if w <= 0 || h <= 0 {
		return 0, 0, 0, 0
	}

	gx := fx*float64(w) - 0.5
	gy := fy*float64(h) - 0.5

	x0 := int(math.Floor(gx))
	y0 := int(math.Floor(gy))
	tx := gx - float64(x0)
	ty := gy - float64(y0)

	at := func(x, y int) (float64, float64, float64, float64) {
		if x < 0 || x >= w || y < 0 || y >= h {
			return 0, 0, 0, 0
		}
		c := img.NRGBAAt(bounds.Min.X+x, bounds.Min.Y+y)
		return rgbaFloat(c)
	}

	r00, g00, b00, a00 := at(x0, y0)
	r10, g10, b10, a10 := at(x0+1, y0)
	r01, g01, b01, a01 := at(x0, y0+1)
	r11, g11, b11, a11 := at(x0+1, y0+1)

	w00 := (1 - tx) * (1 - ty)
	w10 := tx * (1 - ty)
	w01 := (1 - tx) * ty
	w11 := tx * ty

	// Premultiply before interpolating to avoid dark fringes on transparent edges.
	pa := a00*w00 + a10*w10 + a01*w01 + a11*w11
	if pa <= 0 {
		return 0, 0, 0, 0
	}
	pr := r00*a00*w00 + r10*a10*w10 + r01*a01*w01 + r11*a11*w11
	pg := g00*a00*w00 + g10*a10*w10 + g01*a01*w01 + g11*a11*w11
	pb := b00*a00*w00 + b10*a10*w10 + b01*a01*w01 + b11*a11*w11

	return pr / pa, pg / pa, pb / pa, pa
}

func rgbaFloat(c color.NRGBA) (float64, float64, float64, float64) {
	return float64(c.R) / 255.0, float64(c.G) / 255.0, float64(c.B) / 255.0, float64(c.A) / 255.0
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
	w := b.Dx()
	h := b.Dy()
	data := make([]byte, w*h*4)
	off := 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			c := img.NRGBAAt(x, y)
			data[off] = c.A
			data[off+1] = c.R
			data[off+2] = c.G
			data[off+3] = c.B
			off += 4
		}
	}
	return IconPixmap{
		Width:  int32(w),
		Height: int32(h),
		Data:   data,
	}
}
