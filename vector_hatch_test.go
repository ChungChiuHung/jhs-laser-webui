//go:build !windows

package main

import (
	"math"
	"strings"
	"testing"
)

// legacyHorizontalHatch：重構前 driver_usblmc.go / driver_windows.go 內嵌的水平 Even-Odd 填充（原樣搬來當基準）。
func legacyHorizontalHatch(req VectorMarkRequest) []hatchSegment {
	hatchStep := req.HatchStepMM
	if hatchStep > 0 && hatchStep < 0.03 {
		hatchStep = 0.03
	}
	var out []hatchSegment
	if hatchStep <= 0 {
		return out
	}
	type edge struct{ x1, y1, x2, y2 float64 }
	var edges []edge
	for _, pl := range req.Polylines {
		if !pl.Closed || len(pl.Points) < 3 {
			continue
		}
		for i := 0; i < len(pl.Points); i++ {
			p1 := pl.Points[i]
			p2 := pl.Points[(i+1)%len(pl.Points)]
			if math.Abs(p1[1]-p2[1]) > 1e-6 {
				edges = append(edges, edge{p1[0], p1[1], p2[0], p2[1]})
			}
		}
	}
	dirFlip := false
	for y := hatchStep / 2.0; y < req.HeightMM; y += hatchStep {
		var xs []float64
		for _, e := range edges {
			if (e.y1 <= y && e.y2 > y) || (e.y2 <= y && e.y1 > y) {
				t := (y - e.y1) / (e.y2 - e.y1)
				xs = append(xs, e.x1+t*(e.x2-e.x1))
			}
		}
		if len(xs) < 2 {
			continue
		}
		for i := 0; i < len(xs)-1; i++ {
			for j := i + 1; j < len(xs); j++ {
				if xs[j] < xs[i] {
					xs[i], xs[j] = xs[j], xs[i]
				}
			}
		}
		if !dirFlip {
			for k := 0; k+1 < len(xs); k += 2 {
				if xs[k+1]-xs[k] < 0.01 {
					continue
				}
				out = append(out, hatchSegment{xs[k], y, xs[k+1], y})
			}
		} else {
			for k := (len(xs)/2)*2 - 2; k >= 0; k -= 2 {
				if xs[k+1]-xs[k] < 0.01 {
					continue
				}
				out = append(out, hatchSegment{xs[k+1], y, xs[k], y})
			}
		}
		dirFlip = !dirFlip
	}
	return out
}

func square(x0, y0, x1, y1 float64) VectorPolyline {
	return VectorPolyline{Closed: true, Points: [][2]float64{{x0, y0}, {x1, y0}, {x1, y1}, {x0, y1}}}
}

func qrPolylines(t *testing.T) VectorMarkRequest {
	t.Helper()
	qr := GenerateQRVector(QRVectorRequest{Text: "JHS-HATCH", SizeMM: 15, HatchStepMM: 0.08})
	res, err := ParseDXFToVector(strings.NewReader(qr.DXF))
	if err != nil {
		t.Fatal(err)
	}
	return VectorMarkRequest{WidthMM: res.WidthMM, HeightMM: res.HeightMM, Polylines: res.Polylines}
}

// 重構後的水平填充必須與原本兩個驅動內嵌的演算法逐段完全相同（關掉 CrossHatch 時行為不變）。
func TestVectorHatchMatchesLegacyHorizontal(t *testing.T) {
	tri := VectorPolyline{Closed: true, Points: [][2]float64{{0, 10}, {10, 10}, {5, 0}}}
	reqs := []VectorMarkRequest{
		{WidthMM: 10, HeightMM: 10, Polylines: []VectorPolyline{tri}, HatchStepMM: 0.5},
		{WidthMM: 10, HeightMM: 10, Polylines: []VectorPolyline{square(0, 0, 10, 10), square(3, 3, 7, 7)}, HatchStepMM: 0.25},
		{WidthMM: 10, HeightMM: 10, Polylines: []VectorPolyline{square(0, 0, 10, 10)}, HatchStepMM: 0.01}, // < 0.03 → 夾到 0.03
	}
	qr := qrPolylines(t)
	qr.HatchStepMM = 0.08
	reqs = append(reqs, qr)
	for i, req := range reqs {
		got, want := vectorHatchSegments(req), legacyHorizontalHatch(req)
		if len(got) != len(want) || len(got) == 0 {
			t.Fatalf("case %d: %d segments, legacy %d", i, len(got), len(want))
		}
		for k := range got {
			if got[k] != want[k] {
				t.Fatalf("case %d seg %d: %+v, legacy %+v", i, k, got[k], want[k])
			}
		}
	}
}

func TestVectorHatchCrossAddsVerticalPass(t *testing.T) {
	req := VectorMarkRequest{WidthMM: 10, HeightMM: 10, Polylines: []VectorPolyline{square(0, 0, 10, 10)}, HatchStepMM: 1}
	horizontal := vectorHatchSegments(req)
	req.CrossHatch = true
	cross := vectorHatchSegments(req)
	if len(horizontal) != 10 || len(cross) != 20 {
		t.Fatalf("horizontal=%d cross=%d", len(horizontal), len(cross))
	}
	for k, s := range cross[10:] {
		if s.x1 != s.x2 || math.Abs(s.y2-s.y1) < 9.99 {
			t.Fatalf("vertical seg %d = %+v", k, s)
		}
		if wantX := 0.5 + float64(k); math.Abs(s.x1-wantX) > 1e-9 {
			t.Fatalf("vertical seg %d at x=%g, want %g", k, s.x1, wantX)
		}
		if (k%2 == 0) != (s.y1 < s.y2) { // 弓字形：方向逐條交替
			t.Fatalf("vertical seg %d not boustrophedon: %+v", k, s)
		}
	}
}

// Even-Odd：內孔（3..7）裡不得有任何填充線，水平與垂直都一樣。
func TestVectorHatchEvenOddHoleBothAxes(t *testing.T) {
	req := VectorMarkRequest{WidthMM: 10, HeightMM: 10, HatchStepMM: 0.5, CrossHatch: true,
		Polylines: []VectorPolyline{square(0, 0, 10, 10), square(3, 3, 7, 7)}}
	inHole := func(x, y float64) bool { return x > 3+1e-9 && x < 7-1e-9 && y > 3+1e-9 && y < 7-1e-9 }
	for _, s := range vectorHatchSegments(req) {
		for f := 0.05; f < 1; f += 0.1 {
			if x, y := s.x1+(s.x2-s.x1)*f, s.y1+(s.y2-s.y1)*f; inHole(x, y) {
				t.Fatalf("segment %+v crosses the hole at (%g,%g)", s, x, y)
			}
		}
	}
}

func TestVectorHatchOutlineOnlyOpenPathsAndZeroStep(t *testing.T) {
	sq := []VectorPolyline{square(0, 0, 10, 10)}
	if s := vectorHatchSegments(VectorMarkRequest{WidthMM: 10, HeightMM: 10, Polylines: sq, HatchStepMM: 0.1, CrossHatch: true, OutlineOnly: true}); s != nil {
		t.Fatalf("outline_only: %d segments", len(s))
	}
	if s := vectorHatchSegments(VectorMarkRequest{WidthMM: 10, HeightMM: 10, Polylines: sq, CrossHatch: true}); s != nil {
		t.Fatalf("hatch 0: %d segments", len(s))
	}
	open := []VectorPolyline{{Points: [][2]float64{{0, 0}, {10, 0}, {10, 10}}}}
	if s := vectorHatchSegments(VectorMarkRequest{WidthMM: 10, HeightMM: 10, Polylines: open, HatchStepMM: 0.1, CrossHatch: true}); s != nil {
		t.Fatalf("open path must not be hatched: %d segments", len(s))
	}
}

// 實機路徑：cross_hatch 讓 vectorMarkItems 多出一道垂直填充的指令（輪廓 4+1 點 + 每段填充 2 點）。
func TestVectorMarkItemsCrossHatch(t *testing.T) {
	calib := flatCalib() // 結構計數：不含失真補償細分點
	req := VectorMarkRequest{WidthMM: 10, HeightMM: 10, Polylines: []VectorPolyline{square(0, 0, 10, 10)}, HatchStepMM: 1}
	plain, err := vectorMarkItems(calib, req)
	if err != nil {
		t.Fatal(err)
	}
	req.CrossHatch = true
	cross, err := vectorMarkItems(calib, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(plain) != 5+2*10 || len(cross) != 5+2*20 {
		t.Fatalf("items plain=%d cross=%d", len(plain), len(cross))
	}
}

// covered：水平填充線（掃描線 y=py）是否蓋到 px。
func covered(segs []hatchSegment, px, py float64) bool {
	for _, s := range segs {
		if s.y1 == s.y2 && math.Abs(s.y1-py) < 1e-9 && px >= math.Min(s.x1, s.x2) && px <= math.Max(s.x1, s.x2) {
			return true
		}
	}
	return false
}

// 銘板：外框 + 兩個「字」。外框參與 Even-Odd 時會反轉（填背景、字挖空）；外框 NoHatch 或刪除 → 只填字。
func TestVectorHatchNoHatchOuterFrameFillsInnerShapes(t *testing.T) {
	frame := square(0, 0, 40, 20)
	glyphs := []VectorPolyline{square(5, 5, 10, 15), square(15, 5, 20, 15)}
	base := VectorMarkRequest{WidthMM: 40, HeightMM: 20, HatchStepMM: 1}

	inverted := base
	inverted.Polylines = append([]VectorPolyline{frame}, glyphs...)
	segs := vectorHatchSegments(inverted)
	if !covered(segs, 2, 10.5) || covered(segs, 7.5, 10.5) {
		t.Fatalf("with a filled outer frame the background must be filled and the glyph hollow (inverted)")
	}

	noHatchFrame := frame
	noHatchFrame.NoHatch = true
	fixed := base
	fixed.Polylines = append([]VectorPolyline{noHatchFrame}, glyphs...)
	segs = vectorHatchSegments(fixed)
	if covered(segs, 2, 10.5) || !covered(segs, 7.5, 10.5) || !covered(segs, 17.5, 10.5) {
		t.Fatalf("no_hatch frame: glyphs must be filled, background empty")
	}

	deleted := base
	deleted.Polylines = glyphs
	want := vectorHatchSegments(deleted)
	if len(segs) != len(want) {
		t.Fatalf("no_hatch frame (%d segs) must hatch exactly like a deleted frame (%d segs)", len(segs), len(want))
	}
	for i := range want {
		if segs[i] != want[i] {
			t.Fatalf("seg %d: %+v vs deleted-frame %+v", i, segs[i], want[i])
		}
	}
}

// NoHatch 只影響填充：外框輪廓仍送到控制卡（vectorMarkItems 比「刪除外框」多出外框 4+1 點）。
func TestVectorMarkItemsNoHatchKeepsOutline(t *testing.T) {
	calib := flatCalib() // 結構計數：不含失真補償細分點
	frame := square(0, 0, 40, 20)
	frame.NoHatch = true
	glyphs := []VectorPolyline{square(5, 5, 10, 15), square(15, 5, 20, 15)}
	withFrame := VectorMarkRequest{WidthMM: 40, HeightMM: 20, HatchStepMM: 1, Polylines: append([]VectorPolyline{frame}, glyphs...)}
	without := VectorMarkRequest{WidthMM: 40, HeightMM: 20, HatchStepMM: 1, Polylines: glyphs}
	a, err := vectorMarkItems(calib, withFrame)
	if err != nil {
		t.Fatal(err)
	}
	b, err := vectorMarkItems(calib, without)
	if err != nil {
		t.Fatal(err)
	}
	if len(a)-len(b) != 5 {
		t.Fatalf("no_hatch frame must add exactly its 5 outline items: %d vs %d", len(a), len(b))
	}
	marks := 0
	for _, it := range a[:5] {
		if it.mark {
			marks++
		}
	}
	if marks != 4 {
		t.Fatalf("frame outline = 1 jump + 4 marks, got %d marks", marks)
	}
}

// estimateVectorItems（預覽回報的 estimated_cmds）必須與實機 vectorMarkItems 的點數相同。
func TestEstimateVectorItemsMatchesVectorMarkItems(t *testing.T) {
	calib := defaultGalvoCalib()
	qr := qrPolylines(t)
	qr.HatchStepMM, qr.CrossHatch = 0.08, true
	frame := square(0, 0, 40, 20)
	frame.NoHatch = true
	open := VectorPolyline{Points: [][2]float64{{1, 1}, {39, 1}, {39, 19}}}
	for i, req := range []VectorMarkRequest{
		qr,
		{WidthMM: 40, HeightMM: 20, HatchStepMM: 0.5, CrossHatch: true, Polylines: []VectorPolyline{frame, square(5, 5, 10, 15), open}},
		{WidthMM: 40, HeightMM: 20, OutlineOnly: true, HatchStepMM: 0.5, Polylines: []VectorPolyline{square(5, 5, 10, 15)}},
	} {
		items, err := vectorMarkItems(calib, req)
		if err != nil {
			t.Fatal(err)
		}
		if got := estimateVectorItems(req, vectorHatchSegments(req)); got != len(items) {
			t.Fatalf("case %d: estimate %d != vectorMarkItems %d", i, got, len(items))
		}
	}
}
