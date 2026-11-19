package main

import (
	"math"
	"sort"
)

// hatchSegment 是正規化毫米座標（0..WidthMM、0..HeightMM，Y 向下，與 VectorPolyline 相同）中的一段填充線，
// 由 (x1,y1) 掃向 (x2,y2)。
type hatchSegment struct{ x1, y1, x2, y2 float64 }

// minVectorHatchMM：與 QR 填充相同的最小線距，避免過密線距讓同一點重複受熱。
const minVectorHatchMM = 0.03

// vectorHatchSegments 對閉合多邊形做 Even-Odd 掃描線填充（自動挖空內孔），弓字形往返以縮短空跑：
//   - 先做 0°（水平，沿 Y 逐列）；
//   - CrossHatch 時再做 90°（垂直，沿 X 逐行），得到 X + Y 十字交叉填充。
//
// HatchStepMM <= 0 或 OutlineOnly 時只刻輪廓（回傳 nil）。開放路徑與 NoHatch 路徑不參與填充：
// 例如銘板的外框設為 NoHatch，外框就不會讓 Even-Odd 反轉成「填滿背景、文字挖空」。輪廓仍由呼叫端照刻。
// driver_usblmc.go 與 driver_windows.go 的 ExecuteVectorMark 共用這一份，兩者輸出的填充線完全一致。
func vectorHatchSegments(req VectorMarkRequest) []hatchSegment {
	step := req.HatchStepMM
	if req.OutlineOnly || step <= 0 {
		return nil
	}
	if step < minVectorHatchMM {
		step = minVectorHatchMM
	}
	type edge struct{ x1, y1, x2, y2 float64 }
	var edges []edge
	for _, pl := range req.Polylines {
		if !pl.Closed || pl.NoHatch || len(pl.Points) < 3 {
			continue
		}
		for i := range pl.Points {
			p1, p2 := pl.Points[i], pl.Points[(i+1)%len(pl.Points)]
			edges = append(edges, edge{p1[0], p1[1], p2[0], p2[1]})
		}
	}
	if len(edges) == 0 {
		return nil
	}

	var segs []hatchSegment
	// scan：沿 along 軸每隔 step 取一條掃描線，求與所有邊的交點，兩兩配對成填充段。
	// horizontal=true → 掃描線為 y=常數（交點取 x）；false → x=常數（交點取 y）。
	scan := func(horizontal bool, limit float64) {
		dirFlip := false
		for v := step / 2.0; v < limit; v += step {
			var cuts []float64
			for _, e := range edges {
				a1, a2, b1, b2 := e.y1, e.y2, e.x1, e.x2 // 水平掃描：a = y（掃描軸）、b = x（交點）
				if !horizontal {
					a1, a2, b1, b2 = e.x1, e.x2, e.y1, e.y2
				}
				if math.Abs(a1-a2) <= 1e-6 {
					continue // 與掃描線平行的邊不產生交點
				}
				if (a1 <= v && a2 > v) || (a2 <= v && a1 > v) {
					t := (v - a1) / (a2 - a1)
					cuts = append(cuts, b1+t*(b2-b1))
				}
			}
			if len(cuts) < 2 {
				continue
			}
			sort.Float64s(cuts)
			pairs := len(cuts) / 2 * 2
			emit := func(k int, reverse bool) {
				if cuts[k+1]-cuts[k] < 0.01 {
					return
				}
				lo, hi := cuts[k], cuts[k+1]
				if reverse {
					lo, hi = hi, lo
				}
				if horizontal {
					segs = append(segs, hatchSegment{lo, v, hi, v})
				} else {
					segs = append(segs, hatchSegment{v, lo, v, hi})
				}
			}
			if !dirFlip {
				for k := 0; k+1 < pairs; k += 2 {
					emit(k, false)
				}
			} else {
				for k := pairs - 2; k >= 0; k -= 2 {
					emit(k, true)
				}
			}
			dirFlip = !dirFlip
		}
	}
	scan(true, req.HeightMM)
	if req.CrossHatch {
		scan(false, req.WidthMM)
	}
	return segs
}
