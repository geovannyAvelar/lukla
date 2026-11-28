package heightmap

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/petoc/hgt"
)

// Synthetic SRTM3 (1201x1201) DEM where each sample encodes its own
// coordinate, so a generated tile reveals exactly which ground point each of
// its pixels sampled.
const syntheticHgtSamples = 1201

// syntheticElevationScale is meters of "elevation" per degree. 30000 m/deg
// keeps a ~1 degree span inside int16 while resolving ~4 m on the ground.
const syntheticElevationScale = 30000.0

type syntheticAxis int

const (
	encodeLatitude syntheticAxis = iota
	encodeLongitude
)

func writeSyntheticHgt(t *testing.T, dir string, minLat, minLon int, axis syntheticAxis, offset float64) {
	t.Helper()

	ns, ew := "N", "E"
	if minLat < 0 {
		ns = "S"
	}
	if minLon < 0 {
		ew = "W"
	}

	name := fmt.Sprintf("%s%02d%s%03d.hgt", ns, abs(minLat), ew, abs(minLon))
	buf := make([]byte, 2*syntheticHgtSamples*syntheticHgtSamples)

	for r := 0; r < syntheticHgtSamples; r++ {
		lat := float64(minLat) + (float64(syntheticHgtSamples-1-r)+0.5)/syntheticHgtSamples

		for c := 0; c < syntheticHgtSamples; c++ {
			lon := float64(minLon) + (float64(c)+0.5)/syntheticHgtSamples

			v := lat
			if axis == encodeLongitude {
				v = lon
			}

			e := int16(math.Round((v + offset) * syntheticElevationScale))
			binary.BigEndian.PutUint16(buf[2*(r*syntheticHgtSamples+c):], uint16(e))
		}
	}

	if err := os.WriteFile(filepath.Join(dir, name), buf, 0o644); err != nil {
		t.Fatal(err)
	}
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func osmTileLat(y float64, z int) float64 {
	n := math.Pi - 2*math.Pi*y/math.Exp2(float64(z))
	return 180 / math.Pi * math.Atan(math.Sinh(n))
}

func osmTileLon(x float64, z int) float64 {
	return x/math.Exp2(float64(z))*360 - 180
}

// TestGetTileHeightmapMatchesOSMTileBounds is a regression test for tiles
// covering more ground than the OSM tile they represent: the tile side used
// to be the equatorial width (40075km / 2^z), ignoring the cos(lat) shrink
// of Web Mercator tiles, so at ~23S tiles were ~9% too large, overlapping
// their neighbours. Every pixel must sample the ground point at its own
// position inside the Web Mercator tile.
func TestGetTileHeightmapMatchesOSMTileBounds(t *testing.T) {
	t.Parallel()

	// Tiles over São José dos Campos (-23.18, -45.88), all inside the
	// synthetic DEM's S24..S23 / W047..W046 coverage.
	tiles := []struct{ z, x, y int }{
		{10, 381, 581},
		{12, 1525, 2325},
		{14, 6100, 9302},
	}

	const latOffset, lonOffset = 24.0, 46.5

	for _, axis := range []syntheticAxis{encodeLatitude, encodeLongitude} {
		demDir := t.TempDir()

		for _, la := range []int{-24, -23} {
			for _, lo := range []int{-47, -46} {
				offset := latOffset
				if axis == encodeLongitude {
					offset = lonOffset
				}
				writeSyntheticHgt(t, demDir, la, lo, axis, offset)
			}
		}

		dd, err := hgt.OpenDataDir(demDir, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer dd.Close()

		gen := &Generator{ElevationDataset: dd, Dir: t.TempDir()}

		for _, tl := range tiles {
			b, err := gen.GetTileHeightmapFormat(context.Background(), tl.z, tl.x, tl.y, 256, FormatPNG16)
			if err != nil {
				t.Fatalf("tile %v: %s", tl, err)
			}

			decoded, err := png.Decode(bytes.NewReader(b))
			if err != nil {
				t.Fatal(err)
			}

			img := decoded.(*image.Gray16)
			w := img.Bounds().Dx()

			// Tolerance: one SRTM3 cell (~92m) plus resampling slack.
			const toleranceMeters = 150.0

			for _, px := range [][2]int{{0, 0}, {w / 2, w / 2}, {w - 1, w - 1}, {0, w - 1}, {w - 1, 0}} {
				row, col := px[0], px[1]
				fy := float64(tl.y) + (float64(row)+0.5)/float64(w)
				fx := float64(tl.x) + (float64(col)+0.5)/float64(w)

				var want, metersPerDeg float64
				if axis == encodeLatitude {
					want = (osmTileLat(fy, tl.z) + latOffset) * syntheticElevationScale
					metersPerDeg = metersPerDegreeLat
				} else {
					want = (osmTileLon(fx, tl.z) + lonOffset) * syntheticElevationScale
					metersPerDeg = metersPerDegreeLat * math.Cos(osmTileLat(fy, tl.z)*math.Pi/180)
				}

				got := float64(img.Gray16At(col, row).Y)
				errMeters := math.Abs(got-want) / syntheticElevationScale * metersPerDeg

				if errMeters > toleranceMeters {
					t.Errorf("axis %d tile %v pixel (row %d, col %d): sampled %.0f m away from its OSM position",
						axis, tl, row, col, errMeters)
				}
			}
		}
	}
}

// TestTileSamplePointStaysInsideTile is a regression test for low zoom
// levels, where walking a fixed geodesic distance south from the tile's
// corner wrapped around the globe (z=2 tile (0,0) sampled down to ~5S instead
// of stopping at ~66N).
func TestTileSamplePointStaysInsideTile(t *testing.T) {
	t.Parallel()

	for z := 0; z <= 4; z++ {
		n := int(math.Exp2(float64(z)))

		for _, tl := range [][2]int{{0, 0}, {n - 1, n - 1}, {n / 2, n / 2}} {
			x, y := tl[0], tl[1]
			north, south := osmTileLat(float64(y), z), osmTileLat(float64(y+1), z)
			west, east := osmTileLon(float64(x), z), osmTileLon(float64(x+1), z)

			const samples = 64

			for _, idx := range []int{0, samples / 2, samples - 1} {
				lat, lon := tileSamplePoint(z, x, y, samples, idx, idx)

				if lat > north || lat < south || lon < west || lon > east {
					t.Errorf("z=%d tile (%d,%d) sample %d = (%.3f, %.3f) outside tile [%.3f..%.3f]x[%.3f..%.3f]",
						z, x, y, idx, lat, lon, south, north, west, east)
				}
			}
		}
	}
}
