//go:build !windows

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/fstest"
)

func newTestServer(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	t.Setenv("LASER_DRIVER", "sim") // 測試絕不驅動實體控制卡
	dir := t.TempDir()
	store, err := NewQueueStore(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	registerQueueRoutes(mux, NewLaserController(""), store, fstest.MapFS{"queue.html": {Data: []byte("<html>q</html>")}})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, dir
}

func post(t *testing.T, srv *httptest.Server, path string, body any) map[string]any {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(srv.URL+path, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	out["_code"] = float64(resp.StatusCode)
	return out
}

func getQueue(t *testing.T, srv *httptest.Server) map[string]any {
	resp, err := http.Get(srv.URL + "/api/queue")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out
}

func sample(tok, lot, mat string) map[string]any {
	return map[string]any{"lot_name": lot, "token": tok, "material": mat, "product_name": "P",
		"trace_url": "https://trace.johesheng.com/p/" + tok}
}

func TestEnqueueIdempotentAndPresets(t *testing.T) {
	srv, dir := newTestServer(t)
	r := post(t, srv, "/api/queue/enqueue", map[string]any{"items": []any{sample("a", "LOT-1", "SUS304"), sample("b", "LOT-2", "鋁合金")}})
	if r["enqueued"].(float64) != 2 || r["total_pending"].(float64) != 2 {
		t.Fatalf("bad enqueue: %v", r)
	}
	// 重複送入同 token：更新而非新增
	upd := sample("a", "LOT-1", "SUS316")
	upd["product_name"] = "NEW"
	r = post(t, srv, "/api/queue/enqueue", map[string]any{"items": []any{upd}})
	if r["total_pending"].(float64) != 2 {
		t.Fatalf("dup created card: %v", r)
	}
	q := getQueue(t, srv)
	items := q["items"].([]any)
	first := items[0].(map[string]any)
	if first["product_name"] != "NEW" || first["power_pct"].(float64) != 55 || first["speed_word"].(float64) != 380 || first["hatch_step_mm"].(float64) != 0.04 ||
		first["freq_khz"].(float64) != 45 || first["material_preset"] != "ss_matte" || first["size_mm"].(float64) != 12 {
		t.Fatalf("preset/update wrong: %v", first)
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "queue.json")); err != nil {
		t.Fatal("queue.json missing")
	}
}

func TestFlowSelectPreviewMarkAutoNextAndRework(t *testing.T) {
	srv, dir := newTestServer(t)
	post(t, srv, "/api/queue/enqueue", map[string]any{"items": []any{sample("a", "LOT-1", "SUS304"), sample("b", "LOT-2", "SUS304")}})

	s := post(t, srv, "/api/queue/select", map[string]any{"id": "a"})
	if s["ok"] != true || s["qr"].(map[string]any)["ok"] != true {
		t.Fatalf("select: %v", s)
	}
	p := post(t, srv, "/api/queue/preview", map[string]any{"id": "a", "action": "toggle", "size_mm": 12})
	if p["preview_active"] != true {
		t.Fatalf("preview not active: %v", p)
	}
	m := post(t, srv, "/api/queue/mark", map[string]any{"id": "a", "size_mm": 12, "power_pct": 80, "speed_word": 800, "hatch_step_mm": 0.03, "auto_next": true})
	if m["ok"] != true || m["item"].(map[string]any)["status"] != "done" {
		t.Fatalf("mark: %v", m)
	}
	nx := m["next"].(map[string]any)["item"].(map[string]any)
	if nx["id"] != "b" || nx["status"] != "active" {
		t.Fatalf("next: %v", nx)
	}
	q := getQueue(t, srv)
	if q["done_count"].(float64) != 1 || q["active_count"].(float64) != 1 || q["hardware"].(map[string]any)["preview_active"] != false {
		t.Fatalf("counts/preview not stopped: %v", q)
	}
	// 完成項目不可直接 select / mark
	if post(t, srv, "/api/queue/select", map[string]any{"id": "a"})["_code"].(float64) != 409 {
		t.Fatal("select done should 409")
	}
	// Odoo 重送 done 項目 -> 重置 pending 並移至尾端
	post(t, srv, "/api/queue/enqueue", map[string]any{"items": []any{sample("a", "LOT-1", "SUS304")}})
	items := getQueue(t, srv)["items"].([]any)
	last := items[len(items)-1].(map[string]any)
	if last["id"] != "a" || last["status"] != "pending" || last["marked_at"] != nil {
		t.Fatalf("rework: %v", last)
	}
	// 持久化：重新載入
	st, err := NewQueueStore(filepath.Join(dir, "data"))
	if err != nil || len(st.Snapshot().Items) != 2 {
		t.Fatalf("reload: %v", err)
	}
}

func TestStatusDeleteClearDoneAndCORS(t *testing.T) {
	srv, _ := newTestServer(t)
	post(t, srv, "/api/queue/enqueue", map[string]any{"items": []any{sample("a", "L1", ""), sample("b", "L2", "")}})
	post(t, srv, "/api/queue/status", map[string]any{"id": "a", "status": "done"})
	if post(t, srv, "/api/queue/status", map[string]any{"id": "a", "status": "bogus"})["_code"].(float64) != 400 {
		t.Fatal("bogus status should 400")
	}
	if r := post(t, srv, "/api/queue/clear-done", map[string]any{}); r["removed"].(float64) != 1 {
		t.Fatalf("clear: %v", r)
	}
	post(t, srv, "/api/queue/status", map[string]any{"id": "b", "action": "delete"})
	if getQueue(t, srv)["pending_count"].(float64) != 0 {
		t.Fatal("delete failed")
	}
	req, _ := http.NewRequest(http.MethodOptions, srv.URL+"/api/queue/enqueue", nil)
	resp, _ := http.DefaultClient.Do(req)
	if resp.StatusCode != 204 || resp.Header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("cors: %d", resp.StatusCode)
	}
}

// recCtl 包住模擬控制器，記錄實際送給驅動的 QR 打標請求
type recCtl struct {
	LaserController
	marks []QRVectorRequest
}

func (c *recCtl) ExecuteQRCodeMark(req QRVectorRequest) (QRVectorResponse, error) {
	c.marks = append(c.marks, req)
	return c.LaserController.ExecuteQRCodeMark(req)
}

func newRecServer(t *testing.T) (*httptest.Server, string, *recCtl) {
	t.Helper()
	t.Setenv("LASER_DRIVER", "sim")
	dir := t.TempDir()
	store, err := NewQueueStore(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	ctl := &recCtl{LaserController: NewLaserController("")}
	mux := http.NewServeMux()
	registerQueueRoutes(mux, ctl, store, fstest.MapFS{"queue.html": {Data: []byte("<html>q</html>")}})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, dir, ctl
}

func itemByID(t *testing.T, srv *httptest.Server, id string) map[string]any {
	t.Helper()
	for _, x := range getQueue(t, srv)["items"].([]any) {
		if m := x.(map[string]any); m["id"] == id {
			return m
		}
	}
	t.Fatalf("item %s not found", id)
	return nil
}

func TestQueueBatchParams(t *testing.T) {
	srv, dir, _ := newRecServer(t)
	post(t, srv, "/api/queue/enqueue", map[string]any{"items": []any{
		sample("a", "LOT-A", "AL6061 硬陽"), sample("b", "LOT-B", "AL6061 硬陽"), sample("c", "LOT-C", "SUS304")}})
	batch := map[string]any{"ids": []string{"a", "b", "a"}, "size_mm": 20, "power_pct": 35, "speed_word": 450,
		"freq_khz": 20, "hatch_step_mm": 0.08, "cross_hatch": false, "no_border": true}
	r := post(t, srv, "/api/queue/batch-params", batch)
	if r["ok"] != true || r["updated"].(float64) != 2 || len(r["items"].([]any)) != 2 {
		t.Fatalf("batch: %v", r)
	}
	for _, id := range []string{"a", "b"} {
		m := itemByID(t, srv, id)
		if m["size_mm"].(float64) != 20 || m["power_pct"].(float64) != 35 || m["speed_word"].(float64) != 450 ||
			m["freq_khz"].(float64) != 20 || m["hatch_step_mm"].(float64) != 0.08 ||
			m["cross_hatch"] != false || m["no_border"] != true || m["params_customized"] != true {
			t.Fatalf("item %s not updated: %v", id, m)
		}
	}
	if c := itemByID(t, srv, "c"); c["params_customized"] != false || c["size_mm"].(float64) != 12 || c["cross_hatch"] != nil {
		t.Fatalf("unselected item changed: %v", c)
	}

	// 已寫入磁碟：重新載入 queue.json
	st, err := NewQueueStore(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	a, _ := st.Get("a")
	if !a.ParamsCustomized || a.SizeMM != 20 || a.SpeedWord != 450 || a.FreqKHz != 20 || a.CrossHatch == nil || *a.CrossHatch ||
		a.NoBorder == nil || !*a.NoBorder {
		t.Fatalf("not persisted: %+v", a)
	}
	if _, err := os.Stat(filepath.Join(dir, "data", "queue.json.tmp")); !os.IsNotExist(err) {
		t.Fatal("temp file left behind")
	}

	// 驗證：全有或全無
	for _, bad := range []map[string]any{
		{"ids": []string{}, "size_mm": 20},
		{"ids": []string{"a"}},
		{"ids": []string{"a"}, "size_mm": 200},
		{"ids": []string{"a"}, "size_mm": 0.5},
		{"ids": []string{"a"}, "power_pct": 0},
		{"ids": []string{"a"}, "power_pct": 101},
		{"ids": []string{"a"}, "speed_word": 0},
		{"ids": []string{"a"}, "speed_word": 12.5},
		{"ids": []string{"a"}, "hatch_step_mm": -0.1},
		{"ids": []string{"a"}, "freq_khz": 2},
		{"ids": []string{"a"}, "freq_khz": 150},
	} {
		if r := post(t, srv, "/api/queue/batch-params", bad); r["_code"].(float64) != 400 {
			t.Fatalf("expected 400 for %v: %v", bad, r)
		}
	}
	if m := itemByID(t, srv, "a"); m["size_mm"].(float64) != 20 || m["power_pct"].(float64) != 35 {
		t.Fatalf("rejected batch modified item: %v", m)
	}
	if r := post(t, srv, "/api/queue/batch-params", map[string]any{"ids": []string{"zz"}, "size_mm": 15}); r["_code"].(float64) != 404 {
		t.Fatalf("unknown ids: %v", r)
	}
	r = post(t, srv, "/api/queue/batch-params", map[string]any{"ids": []string{"c", "zz"}, "hatch_step_mm": 0})
	if r["updated"].(float64) != 1 || len(r["missing"].([]any)) != 1 {
		t.Fatalf("partial: %v", r)
	}
	if c := itemByID(t, srv, "c"); c["hatch_step_mm"].(float64) != 0 || c["params_customized"] != true || c["size_mm"].(float64) != 12 {
		t.Fatalf("partial batch on c: %v", c)
	}

	// Odoo 重新派送不覆蓋已綁定的參數
	re := sample("a", "LOT-A", "AL6061 硬陽")
	re["size_mm"], re["power_pct"] = 9, 90
	post(t, srv, "/api/queue/enqueue", map[string]any{"items": []any{re}})
	if m := itemByID(t, srv, "a"); m["size_mm"].(float64) != 20 || m["power_pct"].(float64) != 35 {
		t.Fatalf("re-enqueue overwrote customized params: %v", m)
	}
}

func TestQueueMarkUsesBoundParams(t *testing.T) {
	srv, _, ctl := newRecServer(t)
	post(t, srv, "/api/queue/enqueue", map[string]any{"items": []any{sample("a", "LOT-A", "AL"), sample("b", "LOT-B", "AL")}})
	post(t, srv, "/api/queue/batch-params", map[string]any{"ids": []string{"a", "b"}, "size_mm": 20, "power_pct": 35,
		"speed_word": 450, "freq_khz": 50, "hatch_step_mm": 0.08, "cross_hatch": false, "no_border": true})

	// 選取：回傳綁定參數 + 依綁定尺寸產生的 QR
	sel := post(t, srv, "/api/queue/select", map[string]any{"id": "a"})
	it, qr := sel["item"].(map[string]any), sel["qr"].(map[string]any)
	if it["size_mm"].(float64) != 20 || it["params_customized"] != true || qr["overall_mm"].(float64) != 20 || qr["cross_hatch"] != false {
		t.Fatalf("select: item=%v qr overall=%v cross=%v", it, qr["overall_mm"], qr["cross_hatch"])
	}

	// 打標未帶覆寫 → 直接使用綁定參數
	if r := post(t, srv, "/api/queue/mark", map[string]any{"id": "a"}); r["ok"] != true {
		t.Fatalf("mark a: %v", r)
	}
	m := ctl.marks[len(ctl.marks)-1]
	if m.SizeMM != 20 || m.PowerPct != 35 || m.SpeedWord != 450 || m.HatchStepMM != 0.08 || m.FreqKHz != 50 ||
		m.CrossHatch == nil || *m.CrossHatch || !m.NoBorder {
		t.Fatalf("mark a used %+v", m)
	}

	// 部分覆寫：只換功率與 cross_hatch，其餘沿用綁定值
	if r := post(t, srv, "/api/queue/mark", map[string]any{"id": "b", "power_pct": 50, "cross_hatch": true}); r["ok"] != true {
		t.Fatalf("mark b: %v", r)
	}
	m = ctl.marks[len(ctl.marks)-1]
	if m.SizeMM != 20 || m.PowerPct != 50 || m.SpeedWord != 450 || m.CrossHatch == nil || !*m.CrossHatch || !m.NoBorder {
		t.Fatalf("mark b used %+v", m)
	}
	if b := itemByID(t, srv, "b"); b["power_pct"].(float64) != 50 || b["status"] != "done" {
		t.Fatalf("b after mark: %v", b)
	}
	// 覆寫值超出範圍 → 400，不打標
	post(t, srv, "/api/queue/status", map[string]any{"id": "a", "status": "pending"})
	n := len(ctl.marks)
	if r := post(t, srv, "/api/queue/mark", map[string]any{"id": "a", "size_mm": 300}); r["_code"].(float64) != 400 || len(ctl.marks) != n {
		t.Fatalf("invalid override must be rejected before marking: %v", r)
	}

	// 未自訂的項目：沿用材質預設 (AL → 0.08 mm 交叉填充)
	post(t, srv, "/api/queue/enqueue", map[string]any{"items": []any{sample("c", "LOT-C", "AL")}})
	post(t, srv, "/api/queue/mark", map[string]any{"id": "c"})
	m = ctl.marks[len(ctl.marks)-1]
	if m.SizeMM != 12 || m.PowerPct != 65 || m.SpeedWord != 450 || m.FreqKHz != 25 || m.HatchStepMM != 0.08 || m.CrossHatch != nil || m.NoBorder {
		t.Fatalf("default item used %+v", m)
	}
	// 明確 hatch_step_mm = 0 → 僅外框
	post(t, srv, "/api/queue/enqueue", map[string]any{"items": []any{sample("d", "LOT-D", "AL")}})
	post(t, srv, "/api/queue/mark", map[string]any{"id": "d", "hatch_step_mm": 0})
	if m = ctl.marks[len(ctl.marks)-1]; m.HatchStepMM != 0 {
		t.Fatalf("explicit hatch 0 ignored: %+v", m)
	}
}

// 30W 官方材質預設：數值、別名、Odoo 材質 / 表面推定
func TestMaterialPresets30W(t *testing.T) {
	want := map[string]MaterialPreset{
		"al_hard_anodized": {SizeMM: 20, PowerPct: 65, SpeedWord: 450, FreqKHz: 25, HatchStepMM: 0.08, CrossHatch: true},
		"ss_mirror":        {SizeMM: 20, PowerPct: 75, SpeedWord: 250, FreqKHz: 25, HatchStepMM: 0.04, CrossHatch: true},
		"ss_matte":         {SizeMM: 20, PowerPct: 55, SpeedWord: 380, FreqKHz: 45, HatchStepMM: 0.04, CrossHatch: true},
	}
	if len(materialPresets) != 3 {
		t.Fatalf("want 3 presets, got %d", len(materialPresets))
	}
	for k, w := range want {
		p, ok := presetByKey(k)
		if !ok || p.SizeMM != w.SizeMM || p.PowerPct != w.PowerPct || p.SpeedWord != w.SpeedWord || p.FreqKHz != w.FreqKHz ||
			p.HatchStepMM != w.HatchStepMM || p.CrossHatch != w.CrossHatch || p.NoBorder != w.NoBorder || p.Label == "" {
			t.Fatalf("%s = %+v", k, p)
		}
		if err := (queueParams{FreqKHz: &p.FreqKHz, PowerPct: &p.PowerPct, SizeMM: &p.SizeMM}).validate(); err != nil {
			t.Fatalf("%s values must pass validation: %v", k, err)
		}
	}
	if p, _ := presetByKey("al_hard_anodized"); p.Summary != "65% | S:450 | 25kHz | 0.08mm | X+Y" {
		t.Fatalf("summary = %q", p.Summary)
	}
	for alias, key := range map[string]string{"aluminum": "al_hard_anodized", "鋁": "al_hard_anodized", "Aluminium": "al_hard_anodized",
		"stainless": "ss_matte", "不鏽鋼": "ss_matte", "stainless_mirror": "ss_mirror", "Stainless-Mirror": "ss_mirror", "不鏽鋼亮面": "ss_mirror", " SS_MATTE ": "ss_matte"} {
		if p, ok := presetByKey(alias); !ok || p.Key != key {
			t.Fatalf("alias %q -> %q, want %q", alias, p.Key, key)
		}
	}
	if _, ok := presetByKey("copper"); ok {
		t.Fatal("copper has no official 30W preset")
	}
	for _, c := range []struct{ mat, surf, key string }{
		{"SUS304", "鈍化", "ss_matte"}, {"SUS316L", "鏡面拋光", "ss_mirror"}, {"SUS304 #8", "", "ss_mirror"}, {"不鏽鋼 毛絲", "", "ss_matte"},
		{"AL6061 硬陽", "", "al_hard_anodized"}, {"A7075", "硬質陽極", "al_hard_anodized"}, {"鋁合金", "", "al_hard_anodized"}, {"PTFE", "", ""}, {"C1100 銅", "", ""},
	} {
		p, _ := materialDefaultParams(c.mat, c.surf)
		if p.Key != c.key {
			t.Fatalf("materialDefaultParams(%q,%q) = %q, want %q", c.mat, c.surf, p.Key, c.key)
		}
	}
	if cu := enqueueDefaults("C1100 銅", ""); cu.PowerPct != 90 || cu.Key != "" {
		t.Fatalf("copper legacy default: %+v", cu)
	}
}

func TestPresetsAPIAndBatchPreset(t *testing.T) {
	srv, _, _ := newRecServer(t)
	resp, err := http.Get(srv.URL + "/api/presets")
	if err != nil {
		t.Fatal(err)
	}
	var pl struct {
		OK      bool             `json:"ok"`
		Laser   string           `json:"laser"`
		Presets []MaterialPreset `json:"presets"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&pl)
	resp.Body.Close()
	if !pl.OK || len(pl.Presets) != 3 || pl.Presets[0].Key != "al_hard_anodized" || pl.Presets[2].FreqKHz != 45 || pl.Laser == "" {
		t.Fatalf("/api/presets = %+v", pl)
	}

	small := sample("b", "LOT-B", "PTFE")
	small["size_mm"] = 3
	post(t, srv, "/api/queue/enqueue", map[string]any{"items": []any{sample("a", "LOT-A", "PTFE"), small, sample("c", "LOT-C", "PTFE")}})
	// 只給 material_preset：其餘由預設帶入；尺寸 12 (>= 5) 保留、3 mm → 20；material 標籤選填
	r := post(t, srv, "/api/queue/batch-params", map[string]any{"ids": []string{"a", "b"}, "material_preset": "ss_mirror", "material": "SUS304 鏡面"})
	if r["ok"] != true || r["updated"].(float64) != 2 {
		t.Fatalf("batch preset: %v", r)
	}
	a, b := itemByID(t, srv, "a"), itemByID(t, srv, "b")
	for _, m := range []map[string]any{a, b} {
		if m["power_pct"].(float64) != 75 || m["speed_word"].(float64) != 250 || m["freq_khz"].(float64) != 25 || m["hatch_step_mm"].(float64) != 0.04 ||
			m["cross_hatch"] != true || m["no_border"] != false || m["material_preset"] != "ss_mirror" || m["material"] != "SUS304 鏡面" || m["params_customized"] != true {
			t.Fatalf("preset not applied: %v", m)
		}
	}
	if a["size_mm"].(float64) != 12 || b["size_mm"].(float64) != 20 {
		t.Fatalf("size rule: a=%v b=%v", a["size_mm"], b["size_mm"])
	}
	// 預設 + 明確覆寫：覆寫優先，偏離預設 → material_preset 清除
	post(t, srv, "/api/queue/batch-params", map[string]any{"ids": []string{"c"}, "material_preset": "aluminum", "power_pct": 50, "size_mm": 18})
	if c := itemByID(t, srv, "c"); c["power_pct"].(float64) != 50 || c["speed_word"].(float64) != 450 || c["freq_khz"].(float64) != 25 ||
		c["size_mm"].(float64) != 18 || c["material_preset"] != nil || c["material"] != "PTFE" {
		t.Fatalf("override: %v", c)
	}
	// 未知預設 → 400 且不變更
	if r := post(t, srv, "/api/queue/batch-params", map[string]any{"ids": []string{"a"}, "material_preset": "titanium"}); r["_code"].(float64) != 400 {
		t.Fatalf("unknown preset: %v", r)
	}
	// 之後手動改功率 → 預設標記清除
	post(t, srv, "/api/queue/batch-params", map[string]any{"ids": []string{"a"}, "power_pct": 70})
	if m := itemByID(t, srv, "a"); m["material_preset"] != nil || m["speed_word"].(float64) != 250 {
		t.Fatalf("manual edit must clear preset label: %v", m)
	}
}
