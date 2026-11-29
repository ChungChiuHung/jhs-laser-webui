package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"path/filepath"
	"strings"
)

// 向量打標的請求 body 上限：DXF 細分後的折線點可能很多，比一般 JSON API（8 MiB）放寬。
const maxVectorMarkBodyBytes = 16 << 20

// maxVectorFieldMM：與 vectorMarkItems 的工作區一致（模擬驅動也要擋，避免 UI 以為成功）。
const maxVectorFieldMM = markFieldMaxMM

type cadParseResponse struct {
	OK       bool   `json:"ok"`
	Filename string `json:"filename"`
	*CADVectorResult
}

func validateVectorMarkRequest(req VectorMarkRequest) error {
	if len(req.Polylines) == 0 {
		return errors.New("沒有可雕刻的向量路徑")
	}
	if req.WidthMM <= 0 || req.HeightMM <= 0 || req.WidthMM > maxVectorFieldMM || req.HeightMM > maxVectorFieldMM {
		return fmt.Errorf("實體尺寸超出安全工作區範圍 (寬、高需在 0~%g mm)", maxVectorFieldMM)
	}
	// 尺寸 × scale_x / scale_y (與驅動相同：0.7..1.3 以外視為 1.0) 也不可超出場範圍；
	// 實機驅動另有 checkInField 逐點檢查，這裡讓模擬模式 / UI 同樣被擋下
	if req.WidthMM*clampScale(req.ScaleX) > maxVectorFieldMM+1e-9 || req.HeightMM*clampScale(req.ScaleY) > maxVectorFieldMM+1e-9 {
		return fmt.Errorf("雕刻範圍超出 %g × %g mm 場範圍 (尺寸 × scale_x / scale_y)，未開光", maxVectorFieldMM, maxVectorFieldMM)
	}
	return nil
}

// readCADUpload：multipart/form-data 的 file 欄位，或 raw body + ?filename=。
// 經 Odoo /jhs/laser/api 代理時請用 raw body（Odoo 會先解析 multipart 表單，body 轉送不出去）。
func readCADUpload(w http.ResponseWriter, r *http.Request) (string, []byte, error) {
	r.Body = http.MaxBytesReader(w, r.Body, cadMaxFileBytes)
	if strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/form-data") {
		if err := r.ParseMultipartForm(cadMaxFileBytes); err != nil {
			return "", nil, fmt.Errorf("上傳失敗或檔案超過 %d MB：%v", cadMaxFileBytes>>20, err)
		}
		f, hdr, err := r.FormFile("file")
		if err != nil {
			return "", nil, errors.New("缺少 file 欄位")
		}
		defer f.Close()
		data, err := io.ReadAll(f)
		return filepath.Base(hdr.Filename), data, err
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		return "", nil, fmt.Errorf("上傳失敗或檔案超過 %d MB：%v", cadMaxFileBytes>>20, err)
	}
	return filepath.Base(r.URL.Query().Get("filename")), data, nil
}

func registerCADRoutes(mux *http.ServeMux, controller LaserController) {
	// 上傳 .dxf / .dwg → 正規化折線 + 預覽 SVG（只解析，不出光）
	mux.HandleFunc("/api/cad/parse", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, errors.New("Method Not Allowed"))
			return
		}
		name, data, err := readCADUpload(w, r)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if len(data) == 0 {
			writeErr(w, http.StatusBadRequest, errors.New("檔案是空的"))
			return
		}
		ext := strings.ToLower(filepath.Ext(name))
		if ext == "" { // 沒給檔名 → 依檔頭判斷
			ext = ".dxf"
			if bytes.HasPrefix(data, []byte("AC1")) {
				ext = ".dwg"
			}
		}
		var res *CADVectorResult
		switch ext {
		case ".dxf":
			res, err = ParseDXFToVector(bytes.NewReader(data))
		case ".dwg":
			res, err = ParseDWGToVector(r.Context(), data)
		default:
			err = errors.New("只支援 .dxf / .dwg（SVG 請直接在頁面中載入）")
		}
		if err != nil {
			writeErr(w, http.StatusUnprocessableEntity, err)
			return
		}
		if name == "." || name == "/" {
			name = ""
		}
		writeJSON(w, http.StatusOK, cadParseResponse{OK: true, Filename: name, CADVectorResult: res})
	})

	// SVG / DXF / DWG 向量打標（F2 實際出光；實機另受 LASER_USB_ALLOW_EMISSION 管制）
	mux.HandleFunc("/api/vector/mark", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, errors.New("Method Not Allowed"))
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxVectorMarkBodyBytes)
		var req VectorMarkRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("JSON 格式錯誤或內容過大: %v", err))
			return
		}
		if err := validateVectorMarkRequest(req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if err := controller.ExecuteVectorMark(req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":             true,
			"polyline_count": len(req.Polylines),
			"hatch_lines":    len(vectorHatchSegments(req)),
			"cross_hatch":    req.CrossHatch && !req.OutlineOnly && req.HatchStepMM > 0,
		})
	})

	// 打標前預覽：與 /api/vector/mark 相同的請求與填充演算法，只計算、不碰控制卡
	mux.HandleFunc("/api/vector/preview-hatch", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeErr(w, http.StatusMethodNotAllowed, errors.New("Method Not Allowed"))
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxVectorMarkBodyBytes)
		var req VectorMarkRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("JSON 格式錯誤或內容過大: %v", err))
			return
		}
		if err := validateVectorMarkRequest(req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, previewHatch(req))
	})
}

// maxPreviewHatchLines：回傳給瀏覽器繪製的填充線上限；超過時等距抽樣，hatch_line_count 仍為實際數量。
const maxPreviewHatchLines = 15000

type hatchPreviewResponse struct {
	OK             bool         `json:"ok"`
	ContourCount   int          `json:"contour_count"`    // 全部路徑（輪廓都會刻）
	FilledCount    int          `json:"filled_count"`     // 參與填充的閉合路徑
	NoHatchCount   int          `json:"no_hatch_count"`   // 標為只刻輪廓的路徑
	HatchLineCount int          `json:"hatch_line_count"` // 實際填充線數
	HatchLines     [][4]float64 `json:"hatch_lines"`      // [x0, y0, x1, y1]（mm，左上原點、Y 向下）
	DisplayStride  int          `json:"display_stride"`   // 1 = 全部；>1 = 每 N 條取 1 條給畫面
	EstimatedCmds  int          `json:"estimated_cmds"`   // 約等於送往控制卡的定位 / 雕刻點數（同 vectorMarkItems 計數）
	HatchLengthMM  float64      `json:"hatch_length_mm"`  // 填充線總長（實際出光路徑長度的主要部分）
	CrossHatch     bool         `json:"cross_hatch"`
}

func previewHatch(req VectorMarkRequest) hatchPreviewResponse {
	segs := vectorHatchSegments(req)
	res := hatchPreviewResponse{OK: true, ContourCount: len(req.Polylines), HatchLineCount: len(segs),
		EstimatedCmds: estimateVectorItems(req, segs), CrossHatch: req.CrossHatch && !req.OutlineOnly && req.HatchStepMM > 0}
	for _, pl := range req.Polylines {
		switch {
		case pl.NoHatch:
			res.NoHatchCount++
		case pl.Closed && len(pl.Points) >= 3:
			res.FilledCount++
		}
	}
	stride := 1
	if len(segs) > maxPreviewHatchLines {
		stride = (len(segs) + maxPreviewHatchLines - 1) / maxPreviewHatchLines
	}
	res.DisplayStride = stride
	res.HatchLines = make([][4]float64, 0, len(segs)/stride+1)
	for i, s := range segs {
		res.HatchLengthMM += math.Hypot(s.x2-s.x1, s.y2-s.y1)
		if i%stride == 0 {
			res.HatchLines = append(res.HatchLines, [4]float64{cadRound(s.x1), cadRound(s.y1), cadRound(s.x2), cadRound(s.y2)})
		}
	}
	res.HatchLengthMM = math.Round(res.HatchLengthMM*10) / 10
	return res
}

// estimateVectorItems：與實機 vectorMarkItems（2D 失真補償啟用 = 預設）相同的計數：
// 每條輪廓 = 起點 1 + 每段雕刻線依 contourSubdivMM 細分的段數（閉合再加回起點那段）；
// 每條填充線 = 跳到起點 1 + 依 hatchSubdivMM 細分的段數。失真補償關閉時實機不細分，此值為上限。
func estimateVectorItems(req VectorMarkRequest, segs []hatchSegment) int {
	lg := vectorLogical(req)
	n := 0
	for _, h := range segs {
		ax, ay := lg(h.x1, h.y1)
		bx, by := lg(h.x2, h.y2)
		n += 1 + subdivCount(ax, ay, bx, by, hatchSubdivMM)
	}
	for _, pl := range req.Polylines {
		if len(pl.Points) < 2 {
			continue
		}
		x0, y0 := lg(pl.Points[0][0], pl.Points[0][1])
		px, py := x0, y0
		n++
		for i := 1; i < len(pl.Points); i++ {
			x, y := lg(pl.Points[i][0], pl.Points[i][1])
			n += subdivCount(px, py, x, y, contourSubdivMM)
			px, py = x, y
		}
		if pl.Closed {
			n += subdivCount(px, py, x0, y0, contourSubdivMM)
		}
	}
	return n
}
