package main

// DXF / DWG 匯入（2026-11-19）：把 CAD 圖元轉成 VectorMarkRequest 可直接使用的正規化折線。
//
//   - ASCII DXF（R12 ~ 新版 AutoCAD）：ENTITIES 區段的 LINE、LWPOLYLINE、POLYLINE(+VERTEX/SEQEND)、CIRCLE、ARC；
//     圖紙空間（67=1）不刻。其他圖元（INSERT、SPLINE、ELLIPSE、TEXT…）不支援，計入 skipped_entities 回報給前端。
//   - 圓弧（ARC、CIRCLE、LWPOLYLINE / POLYLINE 的 bulge）細分到弦高誤差 <= 0.1 mm；CIRCLE 至少 64 邊。
//   - 開放路徑端點相距 <= 0.02 mm 時自動串接，頭尾相接即成為閉合輪廓，讓 Even-Odd 填充能填滿 CAD 外形。
//   - 座標：CAD 是 Y 向上；輸出改為與 SVG / ExecuteVectorMark 相同的左上原點、Y 向下：
//     x = x_cad - minX、y = maxY - y_cad（範圍 0..WidthMM、0..HeightMM），不會上下顛倒。
//   - 單位：$INSUNITS（英吋、公分、公尺…）換算為 mm；未指定（0）視為 mm。
//   - DWG：以 LibreDWG 的 dwg2dxf 轉成 DXF 後再走同一套解析。

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	cadChordTolMM     = 0.1      // 圓弧細分的最大弦高誤差
	cadStitchTolMM    = 0.02     // 開放路徑端點相接的容許誤差
	cadCircleMinSeg   = 64       // CIRCLE 最少邊數
	cadMaxPoints      = 200000   // 單一檔案向量點數上限（避免惡意 / 超大檔拖垮服務）
	cadMaxFileBytes   = 32 << 20 // 上傳檔案上限 32 MiB
	dwgConvertTimeout = 60 * time.Second
)

// 錯誤訊息（前端直接顯示給操作員）
const (
	msgDWGConverterMissing = "DWG 轉換失敗：容器內找不到 dwg2dxf（LibreDWG）。請確認映像已安裝 LibreDWG，或於 CAD 另存為 AutoCAD R12/2013 DXF 格式後上傳"
	msgDWGConvertFailed    = "DWG 轉換失敗（可能是較新或特殊版本的 DWG），請於 CAD 另存為 AutoCAD R12/2013 DXF 格式後上傳"
)

// CADVectorResult 是 DXF / DWG 解析結果；Polylines 已正規化（左上原點、Y 向下、單位 mm）。
type CADVectorResult struct {
	Format        string           `json:"format"` // "DXF" / "DWG"
	Units         string           `json:"units"`  // 原檔單位（已換算為 mm）
	WidthMM       float64          `json:"width_mm"`
	HeightMM      float64          `json:"height_mm"`
	PolylineCount int              `json:"polyline_count"`
	ClosedCount   int              `json:"closed_count"`
	EntityCount   int              `json:"entity_count"`               // 實際採用的圖元數
	Skipped       map[string]int   `json:"skipped_entities,omitempty"` // 不支援 / 未採用的圖元
	Polylines     []VectorPolyline `json:"polylines"`
	SVG           string           `json:"svg"`
}

type dxfPair struct {
	code int
	val  string
}

type dxfEntity struct {
	typ   string
	pairs []dxfPair
}

func (e dxfEntity) str(code int) (string, bool) {
	for _, p := range e.pairs {
		if p.code == code {
			return p.val, true
		}
	}
	return "", false
}

func (e dxfEntity) num(code int, def float64) float64 {
	if s, ok := e.str(code); ok {
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f
		}
	}
	return def
}

func (e dxfEntity) flags(code int) int {
	return int(e.num(code, 0))
}

// mirrored：OCS 擠出方向 (0,0,-1)（CAD 鏡射常見）→ 依 AutoCAD 任意軸演算法，OCS X 軸 = 世界 -X。
func (e dxfEntity) mirrored() bool {
	return e.num(230, 1) < 0 && math.Abs(e.num(210, 0)) < 1.0/64 && math.Abs(e.num(220, 0)) < 1.0/64
}

// readDXF 讀取成對的 group code / value，回傳 $INSUNITS 與 ENTITIES 區段的圖元。
func readDXF(r io.Reader) (insUnits int, ents []dxfEntity, err error) {
	br := bufio.NewReaderSize(r, 64*1024)
	if head, _ := br.Peek(22); bytes.HasPrefix(head, []byte("AutoCAD Binary DXF")) {
		return 0, nil, errors.New("不支援 Binary DXF，請於 CAD 另存為 ASCII DXF 後上傳")
	}
	sc := bufio.NewScanner(br)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	var section, lastVar string
	var cur *dxfEntity
	expectSectionName := false
	first := true
	for sc.Scan() {
		codeLine := strings.TrimSpace(sc.Text())
		if first {
			codeLine = strings.TrimPrefix(codeLine, "\ufeff")
			first = false
		}
		if !sc.Scan() {
			break
		}
		val := strings.TrimSpace(sc.Text())
		code, cerr := strconv.Atoi(codeLine)
		if cerr != nil {
			return 0, nil, fmt.Errorf("不是有效的 ASCII DXF 檔（group code %q 無法解析）", codeLine)
		}
		if code == 0 {
			if cur != nil {
				ents = append(ents, *cur)
				cur = nil
			}
			switch val {
			case "SECTION":
				expectSectionName = true
				continue
			case "ENDSEC":
				section = ""
				continue
			case "EOF":
				return insUnits, ents, nil
			}
			if section == "ENTITIES" {
				cur = &dxfEntity{typ: val}
			}
			continue
		}
		if expectSectionName && code == 2 {
			section, expectSectionName = val, false
			continue
		}
		switch section {
		case "HEADER":
			if code == 9 {
				lastVar = val
			} else if lastVar == "$INSUNITS" && code == 70 {
				insUnits, _ = strconv.Atoi(val)
			}
		case "ENTITIES":
			if cur != nil {
				cur.pairs = append(cur.pairs, dxfPair{code, val})
			}
		}
	}
	if err := sc.Err(); err != nil {
		return 0, nil, fmt.Errorf("讀取 DXF 失敗：%v", err)
	}
	if cur != nil {
		ents = append(ents, *cur)
	}
	return insUnits, ents, nil
}

// insUnitsToMM：$INSUNITS → (每單位 mm, 名稱)；0（未指定）視為 mm。
func insUnitsToMM(u int) (float64, string) {
	switch u {
	case 1:
		return 25.4, "inch"
	case 2:
		return 304.8, "feet"
	case 5:
		return 10, "cm"
	case 6:
		return 1000, "m"
	case 8:
		return 25.4e-6, "microinch"
	case 9:
		return 0.0254, "mil"
	case 10:
		return 914.4, "yard"
	case 13:
		return 0.001, "micron"
	case 14:
		return 100, "dm"
	case 4:
		return 1, "mm"
	default:
		return 1, "mm (未指定，視為 mm)"
	}
}

// arcSegments：半徑 r、掃掠角 sweep（弧度，取絕對值）需要的分段數，使弦高誤差 <= cadChordTolMM。
func arcSegments(r, sweep float64) int {
	sweep = math.Abs(sweep)
	if r <= 0 || sweep == 0 {
		return 1
	}
	step := math.Pi / 8 // 微小半徑仍保留基本圓度
	if cadChordTolMM < r {
		if s := 2 * math.Acos(1-cadChordTolMM/r); s < step {
			step = s
		}
	}
	return int(math.Max(1, math.Ceil(sweep/step-1e-9)))
}

// arcPoints：圓心 (cx,cy)、半徑 r，自角度 a0 掃掠 sweep（正值 = 逆時針），含起點與終點。
func arcPoints(cx, cy, r, a0, sweep float64, minSeg int) [][2]float64 {
	n := arcSegments(r, sweep)
	if n < minSeg {
		n = minSeg
	}
	pts := make([][2]float64, 0, n+1)
	for i := 0; i <= n; i++ {
		a := a0 + sweep*float64(i)/float64(n)
		pts = append(pts, [2]float64{cx + r*math.Cos(a), cy + r*math.Sin(a)})
	}
	return pts
}

// bulgeArc：p1 → p2 的 bulge 圓弧（bulge = tan(夾角/4)，正值 = 逆時針），回傳不含 p1、不含 p2 的中間點。
func bulgeArc(p1, p2 [2]float64, bulge float64) [][2]float64 {
	dx, dy := p2[0]-p1[0], p2[1]-p1[1]
	chord := math.Hypot(dx, dy)
	if math.Abs(bulge) < 1e-9 || chord < 1e-9 {
		return nil
	}
	theta := 4 * math.Atan(bulge) // 帶正負號的夾角
	r := chord / (2 * math.Sin(math.Abs(theta)/2))
	sign := 1.0
	if bulge < 0 {
		sign = -1
	}
	phi := math.Atan2(dy, dx) + sign*(math.Pi/2-math.Abs(theta)/2)
	cx, cy := p1[0]+r*math.Cos(phi), p1[1]+r*math.Sin(phi)
	a0 := math.Atan2(p1[1]-cy, p1[0]-cx)
	pts := arcPoints(cx, cy, r, a0, theta, 1)
	return pts[1 : len(pts)-1]
}

type cadVertex struct {
	p     [2]float64
	bulge float64
}

// expandVertices：把含 bulge 的頂點序列展開成折線點（閉合時含最後一點 → 第一點的 bulge 弧）。
func expandVertices(vs []cadVertex, closed bool) [][2]float64 {
	var pts [][2]float64
	for i, v := range vs {
		pts = append(pts, v.p)
		if i+1 < len(vs) {
			pts = append(pts, bulgeArc(v.p, vs[i+1].p, v.bulge)...)
		} else if closed {
			pts = append(pts, bulgeArc(v.p, vs[0].p, v.bulge)...)
		}
	}
	return pts
}

type cadPath struct {
	pts    [][2]float64
	closed bool
}

func mirrorX(pts [][2]float64) {
	for i := range pts {
		pts[i][0] = -pts[i][0]
	}
}

// entitiesToPaths 把圖元轉成世界座標（原始單位）的路徑。
func entitiesToPaths(ents []dxfEntity) (paths []cadPath, used int, skipped map[string]int) {
	skipped = map[string]int{}
	for i := 0; i < len(ents); i++ {
		e := ents[i]
		if e.flags(67) == 1 {
			skipped[e.typ+"（圖紙空間）"]++
			continue
		}
		switch e.typ {
		case "LINE":
			p1 := [2]float64{e.num(10, 0), e.num(20, 0)}
			p2 := [2]float64{e.num(11, 0), e.num(21, 0)}
			if math.Hypot(p2[0]-p1[0], p2[1]-p1[1]) < 1e-9 {
				skipped["LINE（長度為 0）"]++
				continue
			}
			paths = append(paths, cadPath{pts: [][2]float64{p1, p2}})
			used++
		case "CIRCLE", "ARC":
			r := e.num(40, 0)
			if r <= 0 {
				skipped[e.typ+"（半徑為 0）"]++
				continue
			}
			cx, cy := e.num(10, 0), e.num(20, 0)
			var pts [][2]float64
			closed := e.typ == "CIRCLE"
			if closed {
				pts = arcPoints(cx, cy, r, 0, 2*math.Pi, cadCircleMinSeg)
				pts = pts[:len(pts)-1] // 閉合多邊形不重複起點
			} else {
				a0 := e.num(50, 0) * math.Pi / 180
				a1 := e.num(51, 0) * math.Pi / 180
				sweep := a1 - a0
				for sweep <= 0 {
					sweep += 2 * math.Pi // ARC 一律由起始角逆時針到結束角
				}
				pts = arcPoints(cx, cy, r, a0, sweep, 1)
			}
			if e.mirrored() {
				mirrorX(pts)
			}
			paths = append(paths, cadPath{pts: pts, closed: closed})
			used++
		case "LWPOLYLINE":
			var vs []cadVertex
			for _, p := range e.pairs {
				switch p.code {
				case 10:
					x, _ := strconv.ParseFloat(p.val, 64)
					vs = append(vs, cadVertex{p: [2]float64{x, 0}})
				case 20:
					if len(vs) > 0 {
						vs[len(vs)-1].p[1], _ = strconv.ParseFloat(p.val, 64)
					}
				case 42:
					if len(vs) > 0 {
						vs[len(vs)-1].bulge, _ = strconv.ParseFloat(p.val, 64)
					}
				}
			}
			if len(vs) < 2 {
				skipped["LWPOLYLINE（頂點不足）"]++
				continue
			}
			closed := e.flags(70)&1 == 1
			pts := expandVertices(vs, closed)
			if e.mirrored() {
				mirrorX(pts)
			}
			paths = append(paths, cadPath{pts: pts, closed: closed})
			used++
		case "POLYLINE":
			flags := e.flags(70)
			var vs []cadVertex
			j := i + 1
			for ; j < len(ents) && ents[j].typ == "VERTEX"; j++ {
				v := ents[j]
				if v.flags(70)&16 != 0 { // 曲線擬合的控制點：不是實際路徑
					continue
				}
				vs = append(vs, cadVertex{p: [2]float64{v.num(10, 0), v.num(20, 0)}, bulge: v.num(42, 0)})
			}
			if j < len(ents) && ents[j].typ == "SEQEND" {
				j++
			}
			i = j - 1
			if flags&(16|64) != 0 {
				skipped["POLYLINE（3D 網格 / 多面網格）"]++
				continue
			}
			if len(vs) < 2 {
				skipped["POLYLINE（頂點不足）"]++
				continue
			}
			closed := flags&1 == 1
			pts := expandVertices(vs, closed)
			if flags&8 == 0 && e.mirrored() { // 3D polyline 是世界座標，不套 OCS
				mirrorX(pts)
			}
			paths = append(paths, cadPath{pts: pts, closed: closed})
			used++
		case "VERTEX", "SEQEND":
			// 孤立的 VERTEX / SEQEND（POLYLINE 已處理過的不會走到這裡）
		default:
			skipped[e.typ]++
		}
	}
	return paths, used, skipped
}

// stitchOpenPaths：端點相距 <= tol 的開放路徑依序串接；頭尾相接（>= 3 個不同點）即成為閉合輪廓。
func stitchOpenPaths(paths []cadPath, tol float64) []cadPath {
	type endRef struct {
		idx   int
		atEnd bool
	}
	cell := func(p [2]float64) [2]int64 {
		return [2]int64{int64(math.Floor(p[0] / tol)), int64(math.Floor(p[1] / tol))}
	}
	var out []cadPath
	var open []int
	grid := map[[2]int64][]endRef{}
	for i, p := range paths {
		if p.closed {
			out = append(out, p)
			continue
		}
		open = append(open, i)
		grid[cell(p.pts[0])] = append(grid[cell(p.pts[0])], endRef{i, false})
		last := p.pts[len(p.pts)-1]
		grid[cell(last)] = append(grid[cell(last)], endRef{i, true})
	}
	used := make([]bool, len(paths))
	near := func(p [2]float64, self int) (endRef, bool) {
		c := cell(p)
		for dx := int64(-1); dx <= 1; dx++ {
			for dy := int64(-1); dy <= 1; dy++ {
				for _, ref := range grid[[2]int64{c[0] + dx, c[1] + dy}] {
					if used[ref.idx] || ref.idx == self {
						continue
					}
					q := paths[ref.idx].pts[0]
					if ref.atEnd {
						q = paths[ref.idx].pts[len(paths[ref.idx].pts)-1]
					}
					if math.Hypot(q[0]-p[0], q[1]-p[1]) <= tol {
						return ref, true
					}
				}
			}
		}
		return endRef{}, false
	}
	reversed := func(pts [][2]float64) [][2]float64 {
		r := make([][2]float64, len(pts))
		for i := range pts {
			r[i] = pts[len(pts)-1-i]
		}
		return r
	}
	for _, i := range open {
		if used[i] {
			continue
		}
		used[i] = true
		chain := append([][2]float64(nil), paths[i].pts...)
		for { // 往尾端延伸
			ref, ok := near(chain[len(chain)-1], i)
			if !ok {
				break
			}
			used[ref.idx] = true
			next := paths[ref.idx].pts
			if ref.atEnd {
				next = reversed(next)
			}
			chain = append(chain, next[1:]...)
		}
		for { // 往起點延伸
			ref, ok := near(chain[0], i)
			if !ok {
				break
			}
			used[ref.idx] = true
			prev := paths[ref.idx].pts
			if !ref.atEnd {
				prev = reversed(prev)
			}
			chain = append(append([][2]float64(nil), prev[:len(prev)-1]...), chain...)
		}
		first, last := chain[0], chain[len(chain)-1]
		if len(chain) >= 4 && math.Hypot(last[0]-first[0], last[1]-first[1]) <= tol {
			out = append(out, cadPath{pts: chain[:len(chain)-1], closed: true})
		} else {
			out = append(out, cadPath{pts: chain})
		}
	}
	return out
}

func cadRound(v float64) float64 { return math.Round(v*10000) / 10000 }

func cadNum(v float64) string { return strconv.FormatFloat(cadRound(v), 'f', -1, 64) }

// ParseDXFToVector 解析 ASCII DXF，回傳正規化（左上原點、Y 向下、mm）的折線與預覽 SVG。
func ParseDXFToVector(r io.Reader) (*CADVectorResult, error) {
	insUnits, ents, err := readDXF(io.LimitReader(r, cadMaxFileBytes+1))
	if err != nil {
		return nil, err
	}
	scale, unitName := insUnitsToMM(insUnits)
	raw, used, skipped := entitiesToPaths(ents)
	paths := stitchOpenPaths(raw, cadStitchTolMM/scale) // 容許誤差以 mm 計，換回原始單位
	total := 0
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	for _, p := range paths {
		total += len(p.pts)
		for _, pt := range p.pts {
			minX, maxX = math.Min(minX, pt[0]), math.Max(maxX, pt[0])
			minY, maxY = math.Min(minY, pt[1]), math.Max(maxY, pt[1])
		}
	}
	if total > cadMaxPoints {
		return nil, fmt.Errorf("檔案向量點數過多（%d 點，上限 %d），請簡化圖面或只保留要雕刻的圖元", total, cadMaxPoints)
	}
	if len(paths) == 0 || math.IsInf(minX, 1) {
		return nil, errors.New("DXF 中找不到可雕刻的 LINE / LWPOLYLINE / POLYLINE / CIRCLE / ARC 圖元")
	}
	res := &CADVectorResult{
		Format:      "DXF",
		Units:       unitName,
		WidthMM:     cadRound((maxX - minX) * scale),
		HeightMM:    cadRound((maxY - minY) * scale),
		EntityCount: used,
	}
	if len(skipped) > 0 {
		res.Skipped = skipped
	}
	for _, p := range paths {
		pl := VectorPolyline{Closed: p.closed, Points: make([][2]float64, len(p.pts))}
		for i, pt := range p.pts {
			pl.Points[i] = [2]float64{cadRound((pt[0] - minX) * scale), cadRound((maxY - pt[1]) * scale)}
		}
		res.Polylines = append(res.Polylines, pl)
		if p.closed {
			res.ClosedCount++
		}
	}
	res.PolylineCount = len(res.Polylines)
	res.SVG = cadPreviewSVG(res)
	return res, nil
}

// cadPreviewSVG：閉合輪廓以 evenodd 淡色填滿（= 實際填充範圍），開放路徑只畫線。
func cadPreviewSVG(res *CADVectorResult) string {
	w, h := math.Max(res.WidthMM, 0.01), math.Max(res.HeightMM, 0.01)
	pathD := func(pl VectorPolyline) string {
		var b strings.Builder
		for i, pt := range pl.Points {
			if i == 0 {
				b.WriteString("M")
			} else {
				b.WriteString(" L")
			}
			b.WriteString(cadNum(pt[0]) + " " + cadNum(pt[1]))
		}
		if pl.Closed {
			b.WriteString(" Z")
		}
		return b.String()
	}
	var closedD, openD []string
	for _, pl := range res.Polylines {
		if pl.Closed {
			closedD = append(closedD, pathD(pl))
		} else {
			openD = append(openD, pathD(pl))
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %s %s" width="%smm" height="%smm" preserveAspectRatio="xMidYMid meet">`,
		cadNum(w), cadNum(h), cadNum(w), cadNum(h))
	if len(closedD) > 0 {
		fmt.Fprintf(&b, `<path d="%s" fill="#DFB890" fill-opacity="0.25" fill-rule="evenodd" stroke="#DFB890" stroke-width="1.2" vector-effect="non-scaling-stroke"/>`,
			strings.Join(closedD, " "))
	}
	if len(openD) > 0 {
		fmt.Fprintf(&b, `<path d="%s" fill="none" stroke="#8FB3B0" stroke-width="1.2" vector-effect="non-scaling-stroke"/>`, strings.Join(openD, " "))
	}
	b.WriteString("</svg>")
	return b.String()
}

// ParseDWGToVector 以 LibreDWG dwg2dxf 把 DWG 轉成 DXF 後解析。
func ParseDWGToVector(ctx context.Context, dwgBytes []byte) (*CADVectorResult, error) {
	if len(dwgBytes) < 6 || !bytes.HasPrefix(dwgBytes, []byte("AC1")) {
		return nil, errors.New("不是有效的 DWG 檔（檔頭不是 AC1xxx）")
	}
	bin, err := exec.LookPath("dwg2dxf")
	if err != nil {
		return nil, errors.New(msgDWGConverterMissing)
	}
	dir, err := os.MkdirTemp("", "jhs-dwg-")
	if err != nil {
		return nil, fmt.Errorf("DWG 轉換失敗：無法建立暫存目錄：%v", err)
	}
	defer os.RemoveAll(dir)
	in, out := filepath.Join(dir, "in.dwg"), filepath.Join(dir, "out.dxf")
	if err := os.WriteFile(in, dwgBytes, 0o600); err != nil {
		return nil, fmt.Errorf("DWG 轉換失敗：無法寫入暫存檔：%v", err)
	}
	ctx, cancel := context.WithTimeout(ctx, dwgConvertTimeout)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, bin, "-y", "-o", out, in)
	cmd.Stdout, cmd.Stderr = io.Discard, &stderr
	runErr := cmd.Run()
	// dwg2dxf 遇到不認得的物件常會回非 0 但仍寫出可用的 DXF → 以輸出檔為準
	data, readErr := os.ReadFile(out)
	if readErr != nil || len(data) == 0 {
		tail := stderr.String()
		if len(tail) > 400 {
			tail = tail[len(tail)-400:]
		}
		log.Printf("[cad] dwg2dxf 失敗：run=%v read=%v stderr=%q", runErr, readErr, tail)
		return nil, errors.New(msgDWGConvertFailed)
	}
	if runErr != nil {
		log.Printf("[cad] dwg2dxf 回傳 %v，但已產生 DXF（%d bytes），繼續解析", runErr, len(data))
	}
	res, err := ParseDXFToVector(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	res.Format = "DWG"
	return res, nil
}
