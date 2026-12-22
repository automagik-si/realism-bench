package eval

import (
	"bytes"
	"image"
	"image/png"
	"math"
	"sort"
)

type TileDiffStats struct {
	MaxTileMAE float64 // max RGB MAE across all 40x40 tiles (0..255)
	P99TileMAE float64 // 99th-percentile tile MAE (0..255)
	MeanMAE    float64 // global mean RGB MAE (0..255)
	DiffFrac2  float64 // fraction of tiles with MAE > 2/255
	TotalTiles int
}

func decodePNGImage(raw []byte) (image.Image, error) {
	return png.Decode(bytes.NewReader(raw))
}

// CompareTiles computes per-tile RGB mean absolute error on 0..255 scale.
func CompareTiles(a, b image.Image, tileSize int) TileDiffStats {
	if tileSize <= 0 {
		tileSize = 40
	}
	ba, bb := a.Bounds(), b.Bounds()
	w := ba.Dx()
	if bb.Dx() < w {
		w = bb.Dx()
	}
	h := ba.Dy()
	if bb.Dy() < h {
		h = bb.Dy()
	}
	if w <= 0 || h <= 0 {
		return TileDiffStats{MaxTileMAE: 255, P99TileMAE: 255, MeanMAE: 255}
	}

	var tileMAEs []float64
	var sumAll float64
	diffOver2 := 0

	rgbaA, okA := a.(*image.RGBA)
	rgbaB, okB := b.(*image.RGBA)
	nrgbaA, okNA := a.(*image.NRGBA)
	nrgbaB, okNB := b.(*image.NRGBA)

	for ty := 0; ty < h; ty += tileSize {
		yEnd := ty + tileSize
		if yEnd > h {
			yEnd = h
		}
		for tx := 0; tx < w; tx += tileSize {
			xEnd := tx + tileSize
			if xEnd > w {
				xEnd = w
			}
			var tileSum float64
			count := 0
			if okA && okB {
				for y := ty; y < yEnd; y++ {
					offA := (y)*rgbaA.Stride + tx*4
					offB := (y)*rgbaB.Stride + tx*4
					for x := tx; x < xEnd; x++ {
						dr := absDiffU8(rgbaA.Pix[offA], rgbaB.Pix[offB])
						dg := absDiffU8(rgbaA.Pix[offA+1], rgbaB.Pix[offB+1])
						db := absDiffU8(rgbaA.Pix[offA+2], rgbaB.Pix[offB+2])
						tileSum += float64(dr+dg+db) / 3.0
						offA += 4
						offB += 4
						count++
					}
				}
			} else if okNA && okNB {
				for y := ty; y < yEnd; y++ {
					offA := (y)*nrgbaA.Stride + tx*4
					offB := (y)*nrgbaB.Stride + tx*4
					for x := tx; x < xEnd; x++ {
						dr := absDiffU8(nrgbaA.Pix[offA], nrgbaB.Pix[offB])
						dg := absDiffU8(nrgbaA.Pix[offA+1], nrgbaB.Pix[offB+1])
						db := absDiffU8(nrgbaA.Pix[offA+2], nrgbaB.Pix[offB+2])
						tileSum += float64(dr+dg+db) / 3.0
						offA += 4
						offB += 4
						count++
					}
				}
			} else {
				for y := ty; y < yEnd; y++ {
					for x := tx; x < xEnd; x++ {
						r1, g1, b1, _ := a.At(ba.Min.X+x, ba.Min.Y+y).RGBA()
						r2, g2, b2, _ := b.At(bb.Min.X+x, bb.Min.Y+y).RGBA()
						dr := math.Abs(float64(r1>>8) - float64(r2>>8))
						dg := math.Abs(float64(g1>>8) - float64(g2>>8))
						db := math.Abs(float64(b1>>8) - float64(b2>>8))
						tileSum += (dr + dg + db) / 3.0
						count++
					}
				}
			}
			mae := tileSum / float64(count)
			tileMAEs = append(tileMAEs, mae)
			sumAll += mae
			if mae > 2.0 {
				diffOver2++
			}
		}
	}
	if len(tileMAEs) == 0 {
		return TileDiffStats{}
	}
	sort.Float64s(tileMAEs)
	p99Idx := int(math.Ceil(0.99*float64(len(tileMAEs)))) - 1
	if p99Idx < 0 {
		p99Idx = 0
	}
	if p99Idx >= len(tileMAEs) {
		p99Idx = len(tileMAEs) - 1
	}
	return TileDiffStats{
		MaxTileMAE: tileMAEs[len(tileMAEs)-1],
		P99TileMAE: tileMAEs[p99Idx],
		MeanMAE:    sumAll / float64(len(tileMAEs)),
		DiffFrac2:  float64(diffOver2) / float64(len(tileMAEs)),
		TotalTiles: len(tileMAEs),
	}
}

// LumaStdDev returns the luminance standard deviation (0..255) over a subsampled grid.
func LumaStdDev(img image.Image) float64 {
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return 0
	}
	stepX := maxInt(1, w/160)
	stepY := maxInt(1, h/90)
	var sum, sumSq float64
	n := 0
	for y := b.Min.Y; y < b.Max.Y; y += stepY {
		for x := b.Min.X; x < b.Max.X; x += stepX {
			r, g, bl, _ := img.At(x, y).RGBA()
			luma := 0.2126*float64(r>>8) + 0.7152*float64(g>>8) + 0.0722*float64(bl>>8)
			sum += luma
			sumSq += luma * luma
			n++
		}
	}
	if n == 0 {
		return 0
	}
	mean := sum / float64(n)
	variance := sumSq/float64(n) - mean*mean
	if variance < 0 {
		variance = 0
	}
	return math.Sqrt(variance)
}

// Check2DBillboardFlag returns true if the left and right off-rail frames are both closely
// explained by a pure horizontal 2D pixel shift of the rail frame (suggesting a flat 2D backdrop/billboard).
func Check2DBillboardFlag(railImg, leftImg, rightImg image.Image) bool {
	bestMAE := func(shifted image.Image) float64 {
		b := railImg.Bounds()
		w, h := b.Dx(), b.Dy()
		best := 255.0
		// Search horizontal shifts in [-10%, +10%] of width on a coarse grid
		maxShift := w / 10
		stepShift := maxInt(2, maxShift/12)
		for dx := -maxShift; dx <= maxShift; dx += stepShift {
			var sum float64
			cnt := 0
			for y := h / 6; y < (5*h)/6; y += maxInt(2, h/45) {
				for x := maxShift; x < w-maxShift; x += maxInt(2, w/80) {
					r1, g1, b1, _ := railImg.At(b.Min.X+x, b.Min.Y+y).RGBA()
					r2, g2, b2, _ := shifted.At(b.Min.X+x+dx, b.Min.Y+y).RGBA()
					sum += (math.Abs(float64(r1>>8)-float64(r2>>8)) +
						math.Abs(float64(g1>>8)-float64(g2>>8)) +
						math.Abs(float64(b1>>8)-float64(b2>>8))) / 3.0
					cnt++
				}
			}
			if cnt > 0 {
				if mae := sum / float64(cnt); mae < best {
					best = mae
				}
			}
		}
		return best
	}
	return bestMAE(leftImg) < 2.2 && bestMAE(rightImg) < 2.2
}

func absDiffU8(a, b uint8) int {
	if a >= b {
		return int(a - b)
	}
	return int(b - a)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
