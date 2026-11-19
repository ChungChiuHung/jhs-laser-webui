//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newCADServer(t *testing.T) *httptest.Server {
	t.Helper()
	t.Setenv("LASER_DRIVER", "sim") // 測試絕不驅動實體控制卡
	mux := http.NewServeMux()
	registerCADRoutes(mux, NewLaserController(""))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func decodeJSON(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}

func TestCADParseAPIMultipartAndRaw(t *testing.T) {
	srv := newCADServer(t)
	qr := GenerateQRVector(QRVectorRequest{Text: "JHS-API-DXF", SizeMM: 20, HatchStepMM: 0.08})

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "part.dxf")
	_, _ = fw.Write([]byte(qr.DXF))
	_ = mw.Close()
	resp, err := http.Post(srv.URL+"/api/cad/parse", mw.FormDataContentType(), &body)
	if err != nil {
		t.Fatal(err)
	}
	out := decodeJSON(t, resp)
	if resp.StatusCode != 200 || out["ok"] != true || out["filename"] != "part.dxf" || out["format"] != "DXF" {
		t.Fatalf("multipart: %d %v", resp.StatusCode, out["error"])
	}
	if int(out["polyline_count"].(float64)) != qr.ContourCount || int(out["closed_count"].(float64)) != qr.ContourCount {
		t.Fatalf("counts: %v / %v, want %d", out["polyline_count"], out["closed_count"], qr.ContourCount)
	}
	if w := out["width_mm"].(float64); math.Abs(w-qr.CodeMM) > 2e-3 {
		t.Fatalf("width_mm = %g, want 1:1 %g", w, qr.CodeMM)
	}
	if pls := out["polylines"].([]any); len(pls) != qr.ContourCount {
		t.Fatalf("polylines len = %d", len(pls))
	}
	if svg, _ := out["svg"].(string); !strings.HasPrefix(svg, "<svg") {
		t.Fatalf("svg = %.60s", svg)
	}

	// raw body + ?filename=（經 Odoo /jhs/laser/api 代理時使用這種）
	raw := dxfDoc(4, ent("CIRCLE", "10", "0", "20", "0", "40", "5"))
	resp, err = http.Post(srv.URL+"/api/cad/parse?filename=round.DXF", "application/octet-stream", strings.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	out = decodeJSON(t, resp)
	if resp.StatusCode != 200 || out["filename"] != "round.DXF" || out["closed_count"].(float64) != 1 || math.Abs(out["width_mm"].(float64)-10) > 1e-3 {
		t.Fatalf("raw: %d %v", resp.StatusCode, out)
	}
}

func TestCADParseAPIRejects(t *testing.T) {
	srv := newCADServer(t)
	cases := []struct {
		url, body string
		code      int
		msg       string
	}{
		{"/api/cad/parse?filename=a.svg", "<svg/>", 422, ".dxf / .dwg"},
		{"/api/cad/parse?filename=a.dxf", "", 400, "空"},
		{"/api/cad/parse?filename=a.dxf", dxfDoc(4), 422, "找不到可雕刻"},
		{"/api/cad/parse?filename=a.dwg", "not a dwg", 422, "不是有效的 DWG"},
	}
	for _, c := range cases {
		resp, err := http.Post(srv.URL+c.url, "application/octet-stream", strings.NewReader(c.body))
		if err != nil {
			t.Fatal(err)
		}
		out := decodeJSON(t, resp)
		if resp.StatusCode != c.code || out["ok"] != false || !strings.Contains(out["error"].(string), c.msg) {
			t.Fatalf("%s: %d %v", c.url, resp.StatusCode, out)
		}
	}
	resp, err := http.Get(srv.URL + "/api/cad/parse")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET = %d", resp.StatusCode)
	}
}

// 之前 svg_studio.html 呼叫的 /api/vector/mark 根本沒有路由（被靜態檔處理器吃掉）→ 這裡鎖住路由存在與驗證。
func TestVectorMarkAPI(t *testing.T) {
	srv := newCADServer(t)
	sq := []VectorPolyline{square(0, 0, 10, 10)}
	ok := post(t, srv, "/api/vector/mark", VectorMarkRequest{
		WidthMM: 10, HeightMM: 10, Polylines: sq, HatchStepMM: 1, CrossHatch: true, PowerPct: 45, SpeedWord: 550, FreqKHz: 40})
	if ok["ok"] != true || ok["hatch_lines"].(float64) != 20 || ok["cross_hatch"] != true {
		t.Fatalf("mark: %v", ok)
	}
	outline := post(t, srv, "/api/vector/mark", VectorMarkRequest{
		WidthMM: 10, HeightMM: 10, Polylines: sq, HatchStepMM: 1, CrossHatch: true, OutlineOnly: true})
	if outline["ok"] != true || outline["hatch_lines"].(float64) != 0 || outline["cross_hatch"] != false {
		t.Fatalf("outline_only: %v", outline)
	}
	for _, bad := range []VectorMarkRequest{
		{WidthMM: 120, HeightMM: 10, Polylines: sq},
		{WidthMM: 10, HeightMM: 10},
	} {
		b, _ := json.Marshal(bad)
		resp, err := http.Post(srv.URL+"/api/vector/mark", "application/json", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		out := decodeJSON(t, resp)
		if resp.StatusCode != 400 || out["ok"] != false {
			t.Fatalf("bad request %+v → %d %v", bad, resp.StatusCode, out)
		}
	}
}
