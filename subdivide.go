package main

import "math"

// 長線段細分（2D 振鏡失真補償用）：失真 pre-warp 只作用在送進 mmToGalvoDAC 的點上，
// 一條 110 mm 直線若只換算兩端點，中段在控制卡上仍是 DAC 直線 → 實體仍然彎曲。
// 因此雕刻線段先在邏輯 mm 空間細分，再逐點 pre-warp；jump（雷射關）只需要端點。
const (
	contourSubdivMM = 4.0 // 輪廓 / 外框 / 形狀：每段 ≤ 4 mm（弦高誤差 < 0.004 mm）
	hatchSubdivMM   = 8.0 // 填充掃描線：每段 ≤ 8 mm（弦高誤差 < 0.016 mm，密集填充的指令數較少）
)

// subdivCount (x0,y0)→(x1,y1) 以每段 ≤ maxStepMM 細分的段數（≥ 1）
func subdivCount(x0, y0, x1, y1, maxStepMM float64) int {
	if !(maxStepMM > 0) {
		return 1
	}
	n := int(math.Ceil(math.Hypot(x1-x0, y1-y0)/maxStepMM - 1e-9))
	if n < 1 {
		n = 1
	}
	return n
}

// subdivideSegment 回傳 (x0,y0)→(x1,y1) 等距細分後的點（不含起點、含終點，終點座標精確等於 (x1,y1)）
func subdivideSegment(x0, y0, x1, y1, maxStepMM float64) [][2]float64 {
	n := subdivCount(x0, y0, x1, y1, maxStepMM)
	pts := make([][2]float64, 0, n)
	for i := 1; i < n; i++ {
		t := float64(i) / float64(n)
		pts = append(pts, [2]float64{x0 + t*(x1-x0), y0 + t*(y1-y0)})
	}
	return append(pts, [2]float64{x1, y1})
}

// clampScale 雕刻比例 scale_x / scale_y：0.7..1.3 以外視為 1.0（驅動與 API 驗證 / 預估共用）
func clampScale(v float64) float64 {
	if v < 0.7 || v > 1.3 {
		return 1.0
	}
	return v
}

// vectorLogical 向量請求的正規化座標（0..W、0..H，Y 向下）→ 邏輯 mm（中心原點、Y 向上、含 scale）
func vectorLogical(req VectorMarkRequest) func(px, py float64) (float64, float64) {
	sx, sy := clampScale(req.ScaleX), clampScale(req.ScaleY)
	halfW, halfH := req.WidthMM/2.0, req.HeightMM/2.0
	return func(px, py float64) (float64, float64) { return (px - halfW) * sx, (halfH - py) * sy }
}
