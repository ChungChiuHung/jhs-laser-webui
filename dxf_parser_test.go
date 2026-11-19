package main

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// ent 組一個 DXF 圖元：ent("LINE", "10", "0", "20", "0", ...)（group code / value 交錯）
func ent(typ string, kv ...string) string {
	if len(kv) == 0 {
		return "0\n" + typ + "\n"
	}
	return "0\n" + typ + "\n" + strings.Join(kv, "\n") + "\n"
}

// dxfDoc 組一份最小 ASCII DXF；insUnits < 0 時不寫 HEADER。
func dxfDoc(insUnits int, entities ...string) string {
	var b strings.Builder
	if insUnits >= 0 {
		b.WriteString("0\nSECTION\n2\nHEADER\n9\n$INSUNITS\n70\n" + strconv.Itoa(insUnits) + "\n0\nENDSEC\n")
	}
	b.WriteString("0\nSECTION\n2\nENTITIES\n")
	for _, e := range entities {
		b.WriteString(e)
	}
	b.WriteString("0\nENDSEC\n0\nEOF\n")
	return b.String()
}

func parseDXFString(t *testing.T, s string) *CADVectorResult {
	t.Helper()
	res, err := ParseDXFToVector(strings.NewReader(s))
	if err != nil {
		t.Fatalf("ParseDXFToVector: %v", err)
	}
	return res
}

func near(a, b, tol float64) bool { return math.Abs(a-b) <= tol }

// maxSagitta：相鄰兩點弦中點到圓心距離與半徑的最大差（= 弦高誤差）
func maxSagitta(pts [][2]float64, cx, cy, r float64, closed bool) float64 {
	worst := 0.0
	n := len(pts)
	last := n - 1
	if closed {
		last = n
	}
	for i := 0; i < last; i++ {
		a, b := pts[i], pts[(i+1)%n]
		mx, my := (a[0]+b[0])/2, (a[1]+b[1])/2
		worst = math.Max(worst, r-math.Hypot(mx-cx, my-cy))
	}
	return worst
}

// /api/qrcode/dxf 產生的 DXF（R12 POLYLINE + VERTEX）→ 解析結果必須與 GenerateQRVector 自己的
// ContoursMM（左上原點、Y 向下）逐點相同（扣掉 quiet zone 偏移）→ 同時驗證解析、Y 翻轉與正規化。
func TestParseDXFQRCodeRoundTrip(t *testing.T) {
	qr := GenerateQRVector(QRVectorRequest{Text: "JHS-DXF-0001", SizeMM: 20, HatchStepMM: 0.08})
	if !qr.OK {
		t.Fatalf("GenerateQRVector: %s", qr.Error)
	}
	res := parseDXFString(t, qr.DXF)
	if res.Format != "DXF" || res.PolylineCount != qr.ContourCount || res.ClosedCount != qr.ContourCount {
		t.Fatalf("format=%s polylines=%d closed=%d, want %d closed contours", res.Format, res.PolylineCount, res.ClosedCount, qr.ContourCount)
	}
	if !near(res.WidthMM, qr.CodeMM, 2e-3) || !near(res.HeightMM, qr.CodeMM, 2e-3) {
		t.Fatalf("size %gx%g, want code_mm %g", res.WidthMM, res.HeightMM, qr.CodeMM)
	}
	offX, offY := math.Inf(1), math.Inf(1)
	for _, c := range qr.ContoursMM {
		for _, p := range c {
			offX, offY = math.Min(offX, p[0]), math.Min(offY, p[1])
		}
	}
	for i, pl := range res.Polylines {
		want := qr.ContoursMM[i]
		if len(pl.Points) != len(want) {
			t.Fatalf("contour %d: %d points, want %d", i, len(pl.Points), len(want))
		}
		for j, p := range pl.Points {
			if !near(p[0], want[j][0]-offX, 2e-3) || !near(p[1], want[j][1]-offY, 2e-3) {
				t.Fatalf("contour %d point %d = %v, want %v (Y 不可上下顛倒)", i, j, p, [2]float64{want[j][0] - offX, want[j][1] - offY})
			}
		}
	}
	if !strings.HasPrefix(res.SVG, "<svg") || !strings.Contains(res.SVG, `fill-rule="evenodd"`) {
		t.Fatalf("svg = %.120s", res.SVG)
	}
}

// 4 條 LINE（方向混雜、端點差 0.01 / 0.005 mm）→ 串成 1 個閉合矩形；遠處的孤立 LINE 維持開放。
func TestParseDXFStitchesLinesIntoClosedShape(t *testing.T) {
	res := parseDXFString(t, dxfDoc(4,
		ent("LINE", "8", "0", "10", "0", "20", "0", "11", "10", "21", "0"),
		ent("LINE", "10", "10.01", "20", "0", "11", "10", "21", "5"),
		ent("LINE", "10", "0", "20", "5", "11", "10", "21", "5"), // 反向
		ent("LINE", "10", "0", "20", "5", "11", "0", "21", "0.005"),
		ent("LINE", "10", "50", "20", "50", "11", "60", "21", "50"),
	))
	if res.PolylineCount != 2 || res.ClosedCount != 1 || res.EntityCount != 5 {
		t.Fatalf("polylines=%d closed=%d entities=%d", res.PolylineCount, res.ClosedCount, res.EntityCount)
	}
	var rect VectorPolyline
	for _, pl := range res.Polylines {
		if pl.Closed {
			rect = pl
		}
	}
	if len(rect.Points) != 4 {
		t.Fatalf("closed rectangle points = %v", rect.Points)
	}
	if !near(res.WidthMM, 60, 1e-9) || !near(res.HeightMM, 50, 1e-9) {
		t.Fatalf("size %gx%g", res.WidthMM, res.HeightMM)
	}
	// 端點差 0.03 mm（> 0.02）→ 不可串接
	gap := parseDXFString(t, dxfDoc(4,
		ent("LINE", "10", "0", "20", "0", "11", "10", "21", "0"),
		ent("LINE", "10", "10.03", "20", "0", "11", "10", "21", "5"),
	))
	if gap.PolylineCount != 2 || gap.ClosedCount != 0 {
		t.Fatalf("0.03 mm gap must not stitch: polylines=%d closed=%d", gap.PolylineCount, gap.ClosedCount)
	}
}

// LWPOLYLINE 兩段 bulge=1（各半圓）→ 直徑 10 的整圓；弦高誤差 <= 0.1 mm；第一段（逆時針）往 CAD 下方 = Y 向下的較大 y。
func TestParseDXFLWPolylineBulge(t *testing.T) {
	res := parseDXFString(t, dxfDoc(4, ent("LWPOLYLINE", "90", "2", "70", "1",
		"10", "0", "20", "0", "42", "1",
		"10", "10", "20", "0", "42", "1")))
	if res.PolylineCount != 1 || res.ClosedCount != 1 {
		t.Fatalf("polylines=%d closed=%d", res.PolylineCount, res.ClosedCount)
	}
	if !near(res.WidthMM, 10, 1e-3) || !near(res.HeightMM, 10, 1e-3) {
		t.Fatalf("size %gx%g", res.WidthMM, res.HeightMM)
	}
	pts := res.Polylines[0].Points
	for _, p := range pts {
		if !near(math.Hypot(p[0]-5, p[1]-5), 5, 1e-3) {
			t.Fatalf("point %v not on the r=5 circle", p)
		}
	}
	if s := maxSagitta(pts, 5, 5, 5, true); s > cadChordTolMM+1e-6 {
		t.Fatalf("chord error %g > %g", s, cadChordTolMM)
	}
	if pts[1][1] <= 5 {
		t.Fatalf("CCW bulge from (0,0) to (10,0) must go below in CAD (y_norm > 5), got %v", pts[1])
	}
}

func TestParseDXFCircleAndArc(t *testing.T) {
	c := parseDXFString(t, dxfDoc(4, ent("CIRCLE", "10", "20", "20", "30", "40", "5")))
	if c.ClosedCount != 1 || len(c.Polylines[0].Points) < cadCircleMinSeg || !near(c.WidthMM, 10, 1e-3) || !near(c.HeightMM, 10, 1e-3) {
		t.Fatalf("circle: closed=%d points=%d size=%gx%g", c.ClosedCount, len(c.Polylines[0].Points), c.WidthMM, c.HeightMM)
	}
	a := parseDXFString(t, dxfDoc(4, ent("ARC", "10", "0", "20", "0", "40", "10", "50", "0", "51", "90")))
	if a.PolylineCount != 1 || a.ClosedCount != 0 {
		t.Fatalf("arc: polylines=%d closed=%d", a.PolylineCount, a.ClosedCount)
	}
	pts := a.Polylines[0].Points
	// CAD (10,0) → (0,10) 逆時針；正規化（minX=0、maxY=10）後 = (10,10) → (0,0)
	if !near(pts[0][0], 10, 1e-6) || !near(pts[0][1], 10, 1e-6) || !near(pts[len(pts)-1][0], 0, 1e-6) || !near(pts[len(pts)-1][1], 0, 1e-6) {
		t.Fatalf("arc endpoints %v → %v", pts[0], pts[len(pts)-1])
	}
	if s := maxSagitta(pts, 0, 10, 10, false); s > cadChordTolMM+1e-6 {
		t.Fatalf("arc chord error %g", s)
	}
}

// ARC + 2 條 LINE 串成閉合的 1/4 圓；鏡射（擠出方向 230=-1）的 ARC 必須換到 -X 才接得起來。
func TestParseDXFArcStitchAndMirroredOCS(t *testing.T) {
	quarter := parseDXFString(t, dxfDoc(4,
		ent("ARC", "10", "0", "20", "0", "40", "10", "50", "0", "51", "90"),
		ent("LINE", "10", "0", "20", "10", "11", "0", "21", "0"),
		ent("LINE", "10", "0", "20", "0", "11", "10", "21", "0"),
	))
	if quarter.PolylineCount != 1 || quarter.ClosedCount != 1 {
		t.Fatalf("quarter disc: polylines=%d closed=%d", quarter.PolylineCount, quarter.ClosedCount)
	}
	mirrored := parseDXFString(t, dxfDoc(4,
		ent("ARC", "10", "0", "20", "0", "40", "10", "50", "0", "51", "90", "210", "0", "220", "0", "230", "-1"),
		ent("LINE", "10", "0", "20", "10", "11", "0", "21", "0"),
		ent("LINE", "10", "0", "20", "0", "11", "-10", "21", "0"),
	))
	if mirrored.PolylineCount != 1 || mirrored.ClosedCount != 1 {
		t.Fatalf("mirrored quarter disc: polylines=%d closed=%d", mirrored.PolylineCount, mirrored.ClosedCount)
	}
}

// 舊式 POLYLINE + VERTEX + SEQEND：閉合旗標、bulge、曲線擬合控制點（VERTEX 70&16）不採用；3D 網格略過。
func TestParseDXFLegacyPolyline(t *testing.T) {
	res := parseDXFString(t, dxfDoc(4,
		ent("POLYLINE", "66", "1", "70", "1"),
		ent("VERTEX", "10", "0", "20", "0"),
		ent("VERTEX", "10", "99", "20", "99", "70", "16"),
		ent("VERTEX", "10", "10", "20", "0", "42", "0"),
		ent("VERTEX", "10", "10", "20", "10"),
		ent("SEQEND"),
		ent("POLYLINE", "66", "1", "70", "16"),
		ent("VERTEX", "10", "0", "20", "0"),
		ent("VERTEX", "10", "1", "20", "1"),
		ent("SEQEND"),
	))
	if res.PolylineCount != 1 || res.ClosedCount != 1 || len(res.Polylines[0].Points) != 3 {
		t.Fatalf("polylines=%d closed=%d points=%v", res.PolylineCount, res.ClosedCount, res.Polylines)
	}
	if res.Skipped["POLYLINE（3D 網格 / 多面網格）"] != 1 {
		t.Fatalf("skipped = %v", res.Skipped)
	}
}

// $INSUNITS=1（英吋）→ 換算 mm；圖紙空間與不支援的圖元不採用，回報於 skipped_entities。
func TestParseDXFUnitsPaperSpaceAndSkipped(t *testing.T) {
	res := parseDXFString(t, dxfDoc(1,
		ent("CIRCLE", "10", "0", "20", "0", "40", "0.5"),
		ent("CIRCLE", "67", "1", "10", "0", "20", "0", "40", "9"),
		ent("INSERT", "2", "BLOCK1", "10", "0", "20", "0"),
		ent("SPLINE", "70", "8"),
	))
	if res.Units != "inch" || !near(res.WidthMM, 25.4, 1e-3) || res.EntityCount != 1 {
		t.Fatalf("units=%s width=%g entities=%d", res.Units, res.WidthMM, res.EntityCount)
	}
	if res.Skipped["CIRCLE（圖紙空間）"] != 1 || res.Skipped["INSERT"] != 1 || res.Skipped["SPLINE"] != 1 {
		t.Fatalf("skipped = %v", res.Skipped)
	}
	noHeader := parseDXFString(t, dxfDoc(-1, ent("CIRCLE", "10", "0", "20", "0", "40", "2")))
	if !strings.HasPrefix(noHeader.Units, "mm") || !near(noHeader.WidthMM, 4, 1e-3) {
		t.Fatalf("no $INSUNITS: units=%s width=%g", noHeader.Units, noHeader.WidthMM)
	}
}

// CAD 三角形頂點在上方 (5,8) → 正規化後在 y=0（Y 向下），底邊在 y=8：不可上下顛倒。
func TestParseDXFFlipsYDown(t *testing.T) {
	res := parseDXFString(t, dxfDoc(4, ent("LWPOLYLINE", "90", "3", "70", "1", "10", "0", "20", "0", "10", "10", "20", "0", "10", "5", "20", "8")))
	want := [][2]float64{{0, 8}, {10, 8}, {5, 0}}
	for i, p := range res.Polylines[0].Points {
		if !near(p[0], want[i][0], 1e-9) || !near(p[1], want[i][1], 1e-9) {
			t.Fatalf("points %v, want %v", res.Polylines[0].Points, want)
		}
	}
}

func TestParseDXFErrors(t *testing.T) {
	cases := map[string]string{
		"AutoCAD Binary DXF\r\n\x1a\x00": "Binary DXF",
		dxfDoc(4):                        "找不到可雕刻",
		"0\nSECTION\nxx\nENTITIES\n":     "group code",
	}
	for in, want := range cases {
		if _, err := ParseDXFToVector(strings.NewReader(in)); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("input %.24q: err=%v, want contains %q", in, err, want)
		}
	}
}

func TestParseDWGConverterMissingAndBadHeader(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	if _, err := ParseDWGToVector(context.Background(), []byte("AC1015\x00\x00\x00\x00")); err == nil || err.Error() != msgDWGConverterMissing {
		t.Fatalf("missing dwg2dxf: err=%v", err)
	}
	if _, err := ParseDWGToVector(context.Background(), []byte("hello world")); err == nil || !strings.Contains(err.Error(), "不是有效的 DWG") {
		t.Fatalf("bad header: err=%v", err)
	}
}

// 整合測試（需要 dwg2dxf 與 DWG 樣本）：JHS_DWG_FIXTURE_DIR=<目錄> go test -run TestParseDWGFixtures
func TestParseDWGFixtures(t *testing.T) {
	dir := os.Getenv("JHS_DWG_FIXTURE_DIR")
	if dir == "" {
		t.Skip("JHS_DWG_FIXTURE_DIR 未設定")
	}
	if _, err := exec.LookPath("dwg2dxf"); err != nil {
		t.Skip("dwg2dxf 不在 PATH")
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.dwg"))
	more, _ := filepath.Glob(filepath.Join(dir, "*", "*.dwg"))
	files = append(files, more...)
	if len(files) == 0 {
		t.Fatalf("no .dwg under %s", dir)
	}
	parsed := 0
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		res, err := ParseDWGToVector(context.Background(), data)
		if err != nil && strings.Contains(err.Error(), "找不到可雕刻") {
			// dwg2dxf 有轉出 DXF，但模型空間沒有支援的圖元（例：LibreDWG 0.14 對 2000/PolyLine2D.dwg 只輸出圖塊定義）
			t.Logf("%-20s 轉換成功，但沒有可雕刻的模型空間圖元：%v", filepath.Base(f), err)
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", filepath.Base(f), err)
			continue
		}
		parsed++
		if res.Format != "DWG" || res.PolylineCount == 0 || (res.WidthMM <= 0 && res.HeightMM <= 0) {
			t.Errorf("%s: %+v", filepath.Base(f), res)
		}
		t.Logf("%-20s %8.3f x %8.3f mm  polylines=%d closed=%d entities=%d units=%s skipped=%v",
			filepath.Base(f), res.WidthMM, res.HeightMM, res.PolylineCount, res.ClosedCount, res.EntityCount, res.Units, res.Skipped)
	}
	if parsed == 0 {
		t.Fatal("沒有任何 DWG 樣本解析成功")
	}
}
