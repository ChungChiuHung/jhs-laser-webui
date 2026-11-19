package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
)

// 向量打標的請求 body 上限：DXF 細分後的折線點可能很多，比一般 JSON API（8 MiB）放寬。
const maxVectorMarkBodyBytes = 16 << 20

// maxVectorFieldMM：與 vectorMarkItems 的安全工作區一致（模擬驅動也要擋，避免 UI 以為成功）。
const maxVectorFieldMM = 95.0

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
}
