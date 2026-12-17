package main

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
	"net/http"
	"strconv"
)

// Email clients don't show SVG, so emails get a PNG of the site's mark: the
// favicon's download icon, white on a rounded BRAND_COLOR tile. It's drawn
// once at startup with the standard library.

const markPx = 84 // shown at 28 px, so sharp on 3x screens

type pt struct{ x, y float64 }

// markStrokes is the icon in the favicon's 32-unit box: an arrow into a tray.
func markStrokes() [][2]pt {
	// The icon is drawn in 24 units, placed at (6, 6) and scaled by 0.8333.
	p := func(x, y float64) pt { return pt{6 + x*20/24, 6 + y*20/24} }
	segs := [][2]pt{
		{p(12, 3), p(12, 14)},
		{p(7.5, 9.5), p(12, 14)},
		{p(12, 14), p(16.5, 9.5)},
		{p(4, 14), p(4, 18)},
		{p(6, 20), p(18, 20)},
		{p(20, 18), p(20, 14)},
	}
	// The tray's rounded corners, as short segments.
	corner := func(cx, cy, from, to float64) {
		const steps = 8
		for i := range steps {
			a1 := from + (to-from)*float64(i)/steps
			a2 := from + (to-from)*float64(i+1)/steps
			segs = append(segs, [2]pt{
				p(cx+2*math.Cos(a1), cy+2*math.Sin(a1)),
				p(cx+2*math.Cos(a2), cy+2*math.Sin(a2)),
			})
		}
	}
	corner(6, 18, math.Pi, math.Pi/2)
	corner(18, 18, math.Pi/2, 0)
	return segs
}

func segmentDistance(q pt, s [2]pt) float64 {
	dx, dy := s[1].x-s[0].x, s[1].y-s[0].y
	t := ((q.x-s[0].x)*dx + (q.y-s[0].y)*dy) / (dx*dx + dy*dy)
	t = math.Max(0, math.Min(1, t))
	return math.Hypot(q.x-(s[0].x+t*dx), q.y-(s[0].y+t*dy))
}

// roundedRectDistance is negative inside a 32-unit square with radius r.
func roundedRectDistance(q pt, r float64) float64 {
	dx := math.Abs(q.x-16) - (16 - r)
	dy := math.Abs(q.y-16) - (16 - r)
	outside := math.Hypot(math.Max(dx, 0), math.Max(dy, 0))
	return outside + math.Min(math.Max(dx, dy), 0) - r
}

func clamp01(v float64) float64 { return math.Max(0, math.Min(1, v)) }

func renderMark(brand string) []byte {
	n, _ := strconv.ParseUint(brand[1:], 16, 32)
	br, bg, bb := float64(n>>16), float64((n>>8)&255), float64(n&255)
	scale := float64(markPx) / 32
	half := 2.6 * 20 / 24 / 2 // stroke width 2.6 in icon units
	segs := markStrokes()

	img := image.NewNRGBA(image.Rect(0, 0, markPx, markPx))
	for y := range markPx {
		for x := range markPx {
			q := pt{(float64(x) + 0.5) / scale, (float64(y) + 0.5) / scale}
			tile := clamp01(0.5 - roundedRectDistance(q, 9)*scale)
			if tile == 0 {
				continue
			}
			d := math.Inf(1)
			for _, s := range segs {
				d = math.Min(d, segmentDistance(q, s))
			}
			ink := clamp01(0.5 + (half-d)*scale)
			mix := func(c float64) uint8 { return uint8(math.Round(c + (255-c)*ink)) }
			img.SetNRGBA(x, y, color.NRGBA{mix(br), mix(bg), mix(bb), uint8(math.Round(tile * 255))})
		}
	}
	var buf bytes.Buffer
	png.Encode(&buf, img)
	return buf.Bytes()
}

func (s *Server) handleMark(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=604800")
	w.Write(s.markPNG)
}
