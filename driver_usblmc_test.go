//go:build !windows

package main

import (
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"
)

func TestLMCCmdEncoding(t *testing.T) {
	pkt := encodeLMCCmd(opSetStandby, 2000, 20, 1)
	want := []byte{0x1d, 0x00, 0xd0, 0x07, 0x14, 0x00, 0x01, 0x00, 0, 0, 0, 0}
	if string(pkt) != string(want) {
		t.Fatalf("SetStandby packet = % X, want % X", pkt, want)
	}
	r := decodeLMCResult([]byte{0x00, 0x00, 0x23, 0x84, 0x09, 0x00, 0x00, 0x00})
	if r.v1 != 0x8423 || r.v2 != 0x0009 || r.v3 != 0 {
		t.Fatalf("decode = %s", r)
	}
	if decodeLMCResult([]byte{0x01}).v0 != 0 {
		t.Fatal("short reply must not panic / produce garbage")
	}
}

func TestLMCIoctlNumbers(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) == 8 && usbdevfsBulk != 0xC0185502 {
		t.Fatalf("USBDEVFS_BULK = %#x, want 0xC0185502 on 64-bit", usbdevfsBulk)
	}
	if usbdevfsClaimInterface != 0x8004550F || usbdevfsReleaseInterface != 0x80045510 {
		t.Fatalf("claim/release = %#x / %#x", usbdevfsClaimInterface, usbdevfsReleaseInterface)
	}
}

// flatCalib 預設校正但關閉 2D 失真補償 (驗證 Mode B 線性比例 / S 曲線 / 指令結構的既有測試用)
func flatCalib() GalvoCalib {
	c := defaultGalvoCalib()
	c.DistKxRad, c.DistKxCross, c.DistKyRad, c.DistKyCross = 0, 0, 0, 0
	return c
}

func TestLMCCalibCenterAndAspect(t *testing.T) {
	c := flatCalib()
	if x, y := c.mmToGalvoDAC(0, 0, false); x != 32768 || y != 32768 {
		t.Fatalf("center = %d,%d", x, y)
	}
	// Mode B：X / Y 對稱比例 → 1:1
	x, _ := c.mmToGalvoDAC(10, 0, false)
	_, y := c.mmToGalvoDAC(0, 10, false)
	if x-32768 != y-32768 {
		t.Fatalf("X/Y must be symmetric: dx=%d dy=%d", int(x)-32768, int(y)-32768)
	}
}

func TestLMCQRItemsInsideField(t *testing.T) {
	req := QRVectorRequest{Text: "LOT-TEST-0001", SizeMM: 12, HatchStepMM: 0.05}
	vec := GenerateQRVector(req)
	if !vec.OK {
		t.Fatal(vec.Error)
	}
	items := qrMarkItems(defaultGalvoCalib(), req, vec)
	if len(items) == 0 {
		t.Fatal("no items")
	}
	for _, it := range items {
		if it.x < 20000 || it.x > 45000 || it.y < 20000 || it.y > 45000 {
			t.Fatalf("12mm QR point outside expected galvo window: %+v", it)
		}
	}
}

func TestLMCDescriptorScan(t *testing.T) {
	root := t.TempDir()
	old := usbRoot
	usbRoot = root
	t.Cleanup(func() { usbRoot = old })

	if _, err := findLMCPath(); err != errLMCNotFound {
		t.Fatalf("empty root: %v", err)
	}
	if usbLMCAvailable() {
		t.Fatal("must not be available without device")
	}
	mk := func(bus, dev string, vid, pid uint16) string {
		d := filepath.Join(root, bus)
		_ = os.MkdirAll(d, 0o755)
		desc := make([]byte, 18)
		desc[0], desc[1] = 18, 0x01
		binary.LittleEndian.PutUint16(desc[8:], vid)
		binary.LittleEndian.PutUint16(desc[10:], pid)
		p := filepath.Join(d, dev)
		if err := os.WriteFile(p, desc, 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	mk("001", "001", 0x1d6b, 0x0002)
	want := mk("001", "008", lmcVID, lmcPID)
	if p, err := findLMCPath(); err != nil || p != want {
		t.Fatalf("found %q, %v", p, err)
	}
}

func TestUsbDriverWithoutDevice(t *testing.T) {
	old := usbRoot
	usbRoot = t.TempDir()
	t.Cleanup(func() { usbRoot = old })

	t.Setenv(envAllowEmission, "")
	d := newUsbLmcDriver("")
	st := d.GetStatus()
	if st.Connected || !strings.Contains(st.Platform, "[USBLMCV4 Hardware]") || st.ErrorMsg == "" {
		t.Fatalf("status without device = %+v", st)
	}
	// 出光安全鎖：未設定 LASER_USB_ALLOW_EMISSION 時，連開啟控制卡都不會嘗試
	if err := d.ExecuteLaserMark(MarkRequest{Shape: "square", SizeMM: 10}); err == nil || !strings.Contains(err.Error(), envAllowEmission) {
		t.Fatalf("laser mark must be gated: %v", err)
	}
	if _, err := d.ExecuteQRCodeMark(QRVectorRequest{Text: "X", SizeMM: 10}); err == nil || !strings.Contains(err.Error(), envAllowEmission) {
		t.Fatalf("QR mark must be gated: %v", err)
	}
	vreq := VectorMarkRequest{WidthMM: 10, HeightMM: 10, Polylines: []VectorPolyline{{Points: [][2]float64{{0, 0}, {10, 0}, {10, 10}}, Closed: true}}}
	if err := d.ExecuteVectorMark(vreq); err == nil || !strings.Contains(err.Error(), envAllowEmission) {
		t.Fatalf("vector mark must be gated: %v", err)
	}
	if err := d.GotoXY(32768, 32768); err != errLMCNotFound {
		t.Fatalf("GotoXY without device: %v", err)
	}
}

func TestControllerSelectionFallsBackToSim(t *testing.T) {
	old := usbRoot
	usbRoot = t.TempDir()
	t.Cleanup(func() { usbRoot = old })

	t.Setenv("LASER_DRIVER", "")
	if _, ok := NewLaserController("").(*SimulatedJczDriver); !ok {
		t.Fatal("auto mode without device must fall back to simulation")
	}
	t.Setenv("LASER_DRIVER", "usb")
	if _, ok := NewLaserController("").(*UsbLmcDriver); !ok {
		t.Fatal("LASER_DRIVER=usb must select usbfs driver")
	}
}

// recorder 模擬 12-byte 指令通道：記錄每個 opcode，回應就緒狀態字；送出 0x0005 直接判定失敗
type recorder struct {
	t    *testing.T
	ops  [][]uint16
	fail uint16 // 送到此 opcode 時回傳錯誤 (0 = 不失敗)
}

func (r *recorder) cmd(op uint16, p ...uint16) (tagResult, error) {
	if op == opForbiddenExecList {
		r.t.Fatalf("opExecuteList (0x0005) must never be sent")
	}
	r.ops = append(r.ops, append([]uint16{op}, p...))
	if r.fail != 0 && op == r.fail {
		return tagResult{}, fmt.Errorf("injected failure on 0x%04X", op)
	}
	if op == opGetPositionXY {
		return tagResult{v1: lmcCenter, v2: lmcCenter, v3: lmcReadyState}, nil
	}
	return tagResult{v3: lmcReadyState}, nil
}

func (r *recorder) opcodes() []uint16 {
	out := make([]uint16, len(r.ops))
	for i, o := range r.ops {
		out[i] = o[0]
	}
	return out
}

func hasPrefix(got []uint16, want ...uint16) bool {
	if len(got) < len(want) {
		return false
	}
	for i := range want {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestLMCGotoXYSequence(t *testing.T) {
	d := newUsbLmcDriver("")
	r := &recorder{t: t}
	if err := d.gotoXYOn(r, 30000, 35000); err != nil {
		t.Fatal(err)
	}
	ops := r.opcodes()
	if !hasPrefix(ops, opGetPositionXY, opReset, opResetList, opSetControlMode, opGotoXY) {
		t.Fatalf("unexpected GotoXY prefix: %04X", ops[:6])
	}
	// 插值：每步不超過 gotoStepDAC，終點至少 4 次停留
	var prev [2]uint16 = [2]uint16{lmcCenter, lmcCenter}
	tail := 0
	for _, o := range r.ops[4:] {
		if o[0] != opGotoXY {
			t.Fatalf("non-GotoXY op during move: %04X", o[0])
		}
		dx, dy := float64(o[1])-float64(prev[0]), float64(o[2])-float64(prev[1])
		if dx*dx+dy*dy > gotoStepDAC*gotoStepDAC+4 {
			t.Fatalf("step too large: %v -> %v", prev, o[1:])
		}
		if o[1] == 30000 && o[2] == 35000 {
			tail++
		}
		prev = [2]uint16{o[1], o[2]}
	}
	if tail < gotoTargetDwell || prev != [2]uint16{30000, 35000} {
		t.Fatalf("target dwell=%d last=%v", tail, prev)
	}
	if d.lastX.Load() != 30000 || d.lastY.Load() != 35000 {
		t.Fatalf("lastX/Y not updated: %d,%d", d.lastX.Load(), d.lastY.Load())
	}
}

// Mode B (實機 60 × 60 mm A/B 測試驗證)：對稱比例 0.875275 → 基礎 521.457、紅光 531.886 DAC/mm
func TestLMCCalibModeBSymmetric(t *testing.T) {
	c := flatCalib()
	if math.Abs(c.effectiveScale()-0.875275) > 1e-9 {
		t.Fatalf("effective scale = %.6f", c.effectiveScale())
	}
	bx, by := c.DACPerMM(false)
	rx, ry := c.DACPerMM(true)
	if math.Abs(bx-521.457) > 0.001 || bx != by || math.Abs(rx-531.886) > 0.001 || rx != ry {
		t.Fatalf("DAC/mm base %.3f/%.3f red %.3f/%.3f", bx, by, rx, ry)
	}
	// 60 mm 紅光方框：半邊 hx = hy = 15956 DAC (±1，四捨五入)，上緣無斜切
	x0, y0 := c.mmToGalvoDAC(-30, 30, true)
	x1, y1 := c.mmToGalvoDAC(30, 30, true)
	_, y3 := c.mmToGalvoDAC(-30, -30, true)
	hx, hy := (int(x1)-int(x0))/2, (int(y0)-int(y3))/2
	if hx < 15955 || hx > 15957 || hx != hy || y0 != y1 {
		t.Fatalf("60mm red half spans hx=%d hy=%d, TL.y=%d TR.y=%d", hx, hy, y0, y1)
	}
	var st BoardStatus
	fillCalibStatus(c, &st)
	if st.CalibScaleX != st.CalibScaleY || st.DacPerMMX != st.DacPerMMY || st.RedDacPerMMX != st.RedDacPerMMY {
		t.Fatalf("status calib not symmetric: %+v", st)
	}
}

func TestLMCLoadMarkCfg7(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "plug"), 0o755)
	cfg := "[LMC_CFG]\r\nFIELDSIZE=1.100000e+002\r\nGALVOASPECT0=8.000000e+001\r\nGALVOASPECT1=9.000000e+001\r\nREDLIGHTSCALE=1.000000e+000\r\nREDLIGHTSCALEY=1.000000e+000\r\nTOTALPARTNUM=12\r\n"
	if err := os.WriteFile(filepath.Join(dir, "plug", "markcfg7"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	c := defaultGalvoCalib()
	var st BoardStatus
	loadMarkCfg7(dir, &c, &st)
	if !st.CfgLoaded || c.Aspect0 != 80 || c.Aspect1 != 90 || st.TotalParts != "12" || math.Abs(st.CalibScaleX-0.85) > 1e-9 {
		t.Fatalf("markcfg7 not parsed: %+v / %+v", c, st)
	}
	var st2 BoardStatus
	c2 := defaultGalvoCalib()
	loadMarkCfg7(t.TempDir(), &c2, &st2)
	if st2.CfgLoaded || st2.DacPerMMX == 0 {
		t.Fatalf("missing markcfg7 must report cfg_loaded=false with default calib: %+v", st2)
	}
}

// 紅光預覽速度上限：任何尺寸每個 opGotoXY ≤ 1 mm (紅光 DAC/mm)，每邊兩端加減速 (轉角前步距 → 0)，四角 10 ms 煞車。
// 舊版 110 mm 邊 48 步雙餘弦中段 ≈ 2950 DAC / 指令 (5.65 mm) → 振鏡跟不上、大框變形勾角。
func TestLMCPreviewSquareBoundedSteps(t *testing.T) {
	flat := flatCalib()
	live := defaultGalvoCalib()
	live.MirrorX = true
	rdpm, _ := flat.DACPerMM(true)
	for _, tc := range []struct {
		c     GalvoCalib
		bound float64
	}{{flat, previewMaxStepMM*rdpm + 1.5}, {live, previewMaxStepMM*rdpm*1.08 + 1.5}} {
		for _, size := range []float64{10, 40, 90, 110} {
			loop := previewLoop(tc.c, "square", size)
			half := size / 2
			var cornerIdx []int
			for i, p := range loop {
				if p.dwell == 10*time.Millisecond {
					cornerIdx = append(cornerIdx, i)
				}
			}
			if len(cornerIdx) != 4 {
				t.Fatalf("size %.0f: corners with braking dwell = %d", size, len(cornerIdx))
			}
			for i, cm := range [][2]float64{{-half, half}, {half, half}, {half, -half}, {-half, -half}} {
				x, y := tc.c.mmToGalvoDAC(cm[0], cm[1], true)
				if loop[cornerIdx[i]].x != x || loop[cornerIdx[i]].y != y {
					t.Fatalf("size %.0f: corner %d = %+v, want (%d,%d)", size, i, loop[cornerIdx[i]], x, y)
				}
			}
			step := func(i int) float64 {
				a, b := loop[i], loop[(i+1)%len(loop)]
				return math.Hypot(float64(b.x)-float64(a.x), float64(b.y)-float64(a.y))
			}
			peak := 0.0
			for i := range loop {
				peak = math.Max(peak, step(i))
			}
			if peak > tc.bound {
				t.Fatalf("size %.0f: max step %.0f DAC > %.0f (≈ %.1f mm)", size, peak, tc.bound, previewMaxStepMM)
			}
			// 每個轉角前後一步 < 0.05 mm (加減速)，邊中段接近上限
			for _, ci := range cornerIdx {
				in, out := step((ci-1+len(loop))%len(loop)), step(ci)
				if in > 0.05*rdpm || out > 0.05*rdpm {
					t.Fatalf("size %.0f: corner %d entry/exit step %.1f / %.1f DAC (not braked)", size, ci, in, out)
				}
			}
			if size >= 40 && peak < 0.9*previewMaxStepMM*rdpm {
				t.Fatalf("size %.0f: cruise step %.0f DAC too slow", size, peak)
			}
		}
	}
	if previewCornerDwell(10) != 10*time.Millisecond || previewCornerDwell(110) != 10*time.Millisecond {
		t.Fatal("corner dwell must be 10ms")
	}
	for _, L := range []float64{0.3, 2, 10, 55, 110, 300} {
		prof := previewProfile(L)
		prev := 0.0
		for k, v := range prof {
			if d := (v - prev) * L; d < 0 || d > previewMaxStepMM+1e-9 {
				t.Fatalf("L=%.1f step %d = %.4f mm", L, k, d)
			}
			prev = v
		}
		if prof[len(prof)-1] != 1 {
			t.Fatalf("L=%.1f profile must end exactly at 1", L)
		}
	}
	if n := len(previewProfile(110)); n < 110 || n > 110+2*previewRampSteps {
		t.Fatalf("110 mm edge steps = %d", n)
	}
	for _, size := range []float64{20, 110} {
		l := previewLoop(live, "circle", size)
		if len(l) < previewMinCircle || len(l) < int(math.Pi*size/previewMaxStepMM) {
			t.Fatalf("circle %.0f points = %d", size, len(l))
		}
		for i := range l {
			a, b := l[i], l[(i+1)%len(l)]
			if math.Hypot(float64(b.x)-float64(a.x), float64(b.y)-float64(a.y)) > previewMaxStepMM*rdpm*1.08+1.5 {
				t.Fatalf("circle %.0f step %d too large", size, i)
			}
		}
	}
	l := previewLoop(live, "cross", 110)
	ends := 0
	for _, p := range l {
		if p.dwell > 0 {
			ends++
		}
	}
	if ends != 4 {
		t.Fatalf("cross endpoints with dwell = %d, want 4", ends)
	}
}

func TestLMCPreviewCornerDwellRepeats(t *testing.T) {
	d := newUsbLmcDriver("")
	r := &recorder{t: t}
	loop := previewLoop(d.calib, "square", 90)
	start := time.Now()
	if err := d.runPreviewLoop(r, loop, func() bool { return false }); err != nil {
		t.Fatal(err)
	}
	if el := time.Since(start); el < 4*10*time.Millisecond {
		t.Fatalf("4 corners x 10ms dwell, loop took only %v", el)
	}
	// 每個轉角連續 opGotoXY 至少 cornerMinRepeats 次
	runs, run := 0, 1
	for i := 1; i < len(r.ops); i++ {
		if r.ops[i][1] == r.ops[i-1][1] && r.ops[i][2] == r.ops[i-1][2] {
			run++
			continue
		}
		if run >= cornerMinRepeats {
			runs++
		}
		run = 1
	}
	if run >= cornerMinRepeats {
		runs++
	}
	if runs != 4 {
		t.Fatalf("corners with >= %d repeats = %d", cornerMinRepeats, runs)
	}
}

func TestLMCPreviewSetupFinishNoEmission(t *testing.T) {
	d := newUsbLmcDriver("")
	d.previewEndUnix.Store(0) // 已逾時：只跑 setup → 收尾
	r := &recorder{t: t}
	if err := d.runPreview(r, previewLoop(d.calib, "square", 15)); err != nil {
		t.Fatal(err)
	}
	d.previewFinish(r)
	ops := r.opcodes()
	if !hasPrefix(ops, opReset, opSetControlMode, opResetList) {
		t.Fatalf("preview setup = %04X", ops)
	}
	for _, op := range r.ops {
		if op[0] == opWritePort && op[1] == outPortRedLight {
			t.Fatal("timed-out preview must never switch the red light on")
		}
	}
	for _, op := range ops {
		if op == opEnableLaser || op == opLaserSignalOn || op == opIPGOpenMO {
			t.Fatalf("red-light preview must not emit (op 0x%04X)", op)
		}
	}
	last := r.ops[len(r.ops)-1]
	if last[0] != opWritePort || last[1] != outPortIdle {
		t.Fatalf("preview must end restoring Out4: %v", last)
	}
	if d.lastX.Load() != lmcCenter || d.lastY.Load() != lmcCenter {
		t.Fatal("preview must end at center")
	}
}

func TestLMCMarkProgramLaserPairing(t *testing.T) {
	p := shapeMarkItems(defaultGalvoCalib(), MarkRequest{Shape: "cross", SizeMM: 10, PowerPct: 30})
	prog := markProgram(p.items, p.speedWord)
	if prog[0][0] != opLaserSignalOff {
		t.Fatal("program must start with laser off")
	}
	on, switches := false, 0
	for _, c := range prog {
		switch c[0] {
		case opLaserSignalOn:
			if on {
				t.Fatal("double LaserSignalOn")
			}
			on = true
			switches++
		case opLaserSignalOff:
			on = false
		case opGotoXY, opHostHold:
		default:
			t.Fatalf("unexpected op 0x%04X in mark program", c[0])
		}
	}
	if on || switches != 2 {
		t.Fatalf("laser must end off; on-switches=%d (cross = 2 strokes)", switches)
	}
	last := prog[len(prog)-1]
	if last[0] != opGotoXY || last[1] != lmcCenter || last[2] != lmcCenter {
		t.Fatalf("program must return to center: %v", last)
	}
}

func TestLMCMarkSetupAndFinish(t *testing.T) {
	d := newUsbLmcDriver("")
	p := shapeMarkItems(d.calib, MarkRequest{Shape: "square", SizeMM: 10, PowerPct: 50})
	r := &recorder{t: t}
	if err := d.markOn(r, p.powerWord, pwmHalfDefault, markProgram(p.items, p.speedWord)); err != nil {
		t.Fatal(err)
	}
	ops := r.opcodes()
	if !hasPrefix(ops, opReset, opEnableLaser, opSetControlMode, opResetList, opWriteAnalogPort1,
		opSetPwmHalfPeriod, opSetPwmPulseWidth, opWritePort, opIPGOpenMO) || r.ops[4][1] != 2048 || r.ops[5][1] != 1000 || r.ops[6][1] != 200 || r.ops[8][1] != 1 {
		t.Fatalf("mark setup = %04X", ops[:9])
	}
	tail := ops[len(ops)-6:]
	want := []uint16{opLaserSignalOff, opIPGOpenMO, opDisableLaser, opGotoXY, opSetStandby, opWritePort}
	if !hasPrefix(tail, want...) || r.ops[len(r.ops)-5][1] != 0 {
		t.Fatalf("mark finish = %04X", tail)
	}

	// USB 錯誤中途發生：仍必須送完整收尾 (雷射關、MO 關)
	r2 := &recorder{t: t, fail: opLaserSignalOn}
	if err := d.markOn(r2, p.powerWord, pwmHalfDefault, markProgram(p.items, p.speedWord)); err == nil {
		t.Fatal("expected error")
	}
	if !hasPrefix(r2.opcodes()[len(r2.ops)-6:], want...) {
		t.Fatalf("abort finish = %04X", r2.opcodes())
	}
}

func dist16(ax, ay, bx, by uint16) float64 {
	return math.Hypot(float64(ax)-float64(bx), float64(ay)-float64(by))
}

// 20 × 20 mm QR：外框 + 長 jump 煞車停留 + 開光前後停留 + mark 步距 ≤ 64 DAC
func TestLMCQRMarkProgramTiming(t *testing.T) {
	c := flatCalib()
	req := QRVectorRequest{Text: "LOT-2026-11-18-0001", SizeMM: 20, HatchStepMM: 0.1, SpeedWord: 2000}
	vec := GenerateQRVector(req)
	if !vec.OK || vec.QuietZone < 2 || math.Abs(vec.OverallMM-20) > 1e-6 {
		t.Fatalf("vec: ok=%v quiet=%d overall=%.3f", vec.OK, vec.QuietZone, vec.OverallMM)
	}
	items := qrMarkItems(c, req, vec)

	// 外框：jump 到左上 → 4 條 mark 邊，跨距 = 20 mm × 521.457 DAC/mm
	if items[0].mark || !items[1].mark || !items[4].mark || items[4].x != items[0].x || items[4].y != items[0].y {
		t.Fatalf("border frame missing: %+v", items[:5])
	}
	dx, _ := c.DACPerMM(false)
	if w := float64(int(items[1].x) - int(items[0].x)); math.Abs(w-20*dx) > 2 {
		t.Fatalf("border width = %.0f DAC, want %.0f", w, 20*dx)
	}
	noBorder := req
	noBorder.NoBorder = true
	if len(qrMarkItems(c, noBorder, vec)) != len(items)-5 {
		t.Fatal("no_border must drop the 5 frame items")
	}

	prog := markProgram(items, req.SpeedWord) // speedWord 2000 → 仍限制 64 DAC/步
	on := false
	var cur [2]uint16 = [2]uint16{lmcCenter, lmcCenter}
	holds, lastHold := 0, -10
	for i, op := range prog {
		switch op[0] {
		case opHostHold:
			if op[3] != 2500 || op[4] < 12 || on {
				t.Fatalf("op %d: bad jump hold %v (laser on=%v)", i, op, on)
			}
			if op[1] != cur[0] || op[2] != cur[1] {
				t.Fatalf("op %d: hold not at jump target", i)
			}
			holds++
			lastHold = i
		case opLaserSignalOn:
			// 開光前：最近一次移動若為長 jump，必須剛完成煞車停留
			if prog[i-1][0] != opHostHold && prog[i-1][0] != opGotoXY {
				t.Fatalf("op %d: unexpected op before laser on: %v", i, prog[i-1])
			}
			for k := 1; k <= laserOnDwell; k++ {
				if prog[i+k][0] != opGotoXY || prog[i+k][1] != cur[0] || prog[i+k][2] != cur[1] {
					t.Fatalf("op %d: laser-on pre-dwell missing at start point", i)
				}
			}
			on = true
		case opLaserSignalOff:
			if on {
				for k := 1; k <= laserOffDwell; k++ {
					if prog[i-k][0] != opGotoXY || prog[i-k][1] != cur[0] || prog[i-k][2] != cur[1] {
						t.Fatalf("op %d: laser-off end dwell missing", i)
					}
				}
			}
			on = false
		case opGotoXY:
			d := dist16(cur[0], cur[1], op[1], op[2])
			if on && d > markMaxStepDAC+1 {
				t.Fatalf("op %d: mark step %.0f DAC > 64", i, d)
			}
			if !on && d > jumpStepDAC+1 {
				t.Fatalf("op %d: jump step %.0f DAC > 512", i, d)
			}
			// 長 jump (> 500 DAC 累積) 到達後必須先 hold 才能開光
			cur = [2]uint16{op[1], op[2]}
		}
	}
	if holds == 0 || lastHold < 0 {
		t.Fatal("no jump braking holds generated")
	}
	// 每個長 jump 後、開光前都有 hold
	jumpStart := [2]uint16{lmcCenter, lmcCenter}
	on = false
	cur = jumpStart
	held := true
	for i, op := range prog {
		switch op[0] {
		case opLaserSignalOff:
			on, jumpStart, held = false, cur, true
		case opGotoXY:
			cur = [2]uint16{op[1], op[2]}
			if !on && dist16(jumpStart[0], jumpStart[1], cur[0], cur[1]) > jumpHoldMinDAC {
				held = false
			}
		case opHostHold:
			held = true
		case opLaserSignalOn:
			if !held {
				t.Fatalf("op %d: laser on after a >500 DAC jump without 2.5ms hold", i)
			}
			on = true
		}
	}
	// 一個 20 mm QR 模組 (≈ 0.69 mm) 至少 5 點
	if mod := math.Ceil(vec.ModuleMM * dx / markStepDAC(req.SpeedWord)); mod < 5 {
		t.Fatalf("points per module = %.1f", mod)
	}
}

func TestLMCHostHoldExecution(t *testing.T) {
	d := newUsbLmcDriver("")
	r := &recorder{t: t}
	prog := markProgram([]lmcItem{{x: 20000, y: 32768}, {mark: true, x: 21000, y: 32768}}, 450)
	start := time.Now()
	if err := d.markOn(r, 1000, pwmHalfDefault, prog); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < jumpHoldDwell {
		t.Fatal("hold must last >= 2.5ms")
	}
	// 0xF0D0 絕不送出；jump 目標 (20000, 32768) 連續 ≥ 12 次 GotoXY 後才 LaserSignalOn
	run := 0
	for _, o := range r.ops {
		if o[0] == opHostHold {
			t.Fatal("host-only hold op leaked to device")
		}
		if o[0] == opGotoXY && o[1] == 20000 && o[2] == 32768 {
			run++
		}
		if o[0] == opLaserSignalOn {
			break
		}
	}
	if run < jumpHoldRepeats {
		t.Fatalf("jump target repeats before laser on = %d", run)
	}
}

func TestLMCQRQuietZoneMinimum(t *testing.T) {
	t.Setenv(envAllowEmission, "")
	d := newUsbLmcDriver("")
	vec, err := d.ExecuteQRCodeMark(QRVectorRequest{Text: "X", SizeMM: 20, QuietZone: 1})
	if err == nil || vec.QuietZone != qrMarkMinQuiet {
		t.Fatalf("quiet zone = %d (err=%v), want >= %d and gated", vec.QuietZone, err, qrMarkMinQuiet)
	}
}

// X + Y 交叉填充：GenerateQRVector 同時產生水平 (y0 == y1) 與垂直 (x0 == x1) 線段，弓字形交替，
// 每個暗模組都被兩個方向的線穿過、線段只覆蓋暗模組
func TestQRCrossHatchSegments(t *testing.T) {
	req := QRVectorRequest{Text: "LOT-2026-11-18-0001", SizeMM: 20, HatchStepMM: qrDefaultHatchMM}
	vec := GenerateQRVector(req)
	if !vec.OK || !vec.CrossHatch || vec.HatchStepMM != 0.08 || vec.HatchCount != len(vec.HatchMM) {
		t.Fatalf("vec: ok=%v cross=%v step=%v count=%d", vec.OK, vec.CrossHatch, vec.HatchStepMM, vec.HatchCount)
	}
	mat, _, _, _ := encodePureQR(req.Text, req.ECC)
	n := mat.size
	m := (vec.OverallMM) / float64(n+2*vec.QuietZone)
	q := float64(vec.QuietZone) * m
	const eps = 1e-9
	var hSegs, vSegs int
	hitH := make([][]bool, n)
	hitV := make([][]bool, n)
	for i := range hitH {
		hitH[i], hitV[i] = make([]bool, n), make([]bool, n)
	}
	seenV := false
	var lastDir float64
	var lastLine float64 = -1
	for i, s := range vec.HatchMM {
		x0, y0, x1, y1 := s[0][0], s[0][1], s[1][0], s[1][1]
		horiz := math.Abs(y0-y1) < eps && math.Abs(x0-x1) > eps
		vert := math.Abs(x0-x1) < eps && math.Abs(y0-y1) > eps
		if !horiz && !vert {
			t.Fatalf("seg %d is neither horizontal nor vertical: %v", i, s)
		}
		if horiz && seenV {
			t.Fatalf("seg %d: horizontal pass must finish before vertical pass", i)
		}
		// 弓字形：同一條線方向相同，換線後方向反轉
		line, dir := y0, x1-x0
		if vert {
			if !seenV {
				lastLine = -1
			}
			seenV = true
			vSegs++
			line, dir = x0, y1-y0
		} else {
			hSegs++
		}
		if lastLine >= 0 {
			if math.Abs(line-lastLine) < eps && dir*lastDir < 0 {
				t.Fatalf("seg %d: direction changed within one scanline", i)
			}
			if math.Abs(line-lastLine) > eps && dir*lastDir > 0 {
				t.Fatalf("seg %d: serpentine must alternate direction between scanlines", i)
			}
		}
		lastLine, lastDir = line, dir
		// 端點對齊模組邊界；涵蓋的模組必須全為暗模組
		a, b := math.Min(x0, x1), math.Max(x0, x1)
		fixed := y0
		if vert {
			a, b, fixed = math.Min(y0, y1), math.Max(y0, y1), x0
		}
		ka, kb := (a-q)/m, (b-q)/m
		if math.Abs(ka-math.Round(ka)) > 1e-6 || math.Abs(kb-math.Round(kb)) > 1e-6 {
			t.Fatalf("seg %d endpoints not on module boundary: %v", i, s)
		}
		fi := int((fixed - q) / m)
		for k := int(math.Round(ka)); k < int(math.Round(kb)); k++ {
			if horiz {
				if !mat.modules[fi][k] {
					t.Fatalf("seg %d covers light module r=%d c=%d", i, fi, k)
				}
				hitH[fi][k] = true
			} else {
				if !mat.modules[k][fi] {
					t.Fatalf("seg %d covers light module r=%d c=%d", i, k, fi)
				}
				hitV[k][fi] = true
			}
		}
	}
	if hSegs == 0 || vSegs == 0 {
		t.Fatalf("need both directions: horizontal=%d vertical=%d", hSegs, vSegs)
	}
	for r := 0; r < n; r++ {
		for c := 0; c < n; c++ {
			if mat.modules[r][c] && (!hitH[r][c] || !hitV[r][c]) {
				t.Fatalf("dark module r=%d c=%d not crossed by both passes (h=%v v=%v)", r, c, hitH[r][c], hitV[r][c])
			}
		}
	}

	// cross_hatch=false → 只有水平 pass (與交叉版前半段完全相同)
	off := false
	hOnly := GenerateQRVector(QRVectorRequest{Text: req.Text, SizeMM: 20, HatchStepMM: 0.08, CrossHatch: &off})
	if hOnly.CrossHatch || hOnly.HatchCount != hSegs {
		t.Fatalf("cross off: cross=%v count=%d want %d", hOnly.CrossHatch, hOnly.HatchCount, hSegs)
	}
	// hatch 0 → 僅外框
	if o := GenerateQRVector(QRVectorRequest{Text: req.Text, SizeMM: 20}); o.HatchCount != 0 || o.CrossHatch {
		t.Fatalf("hatch 0 must be outline only: %d", o.HatchCount)
	}
	// qrMarkItems：每段填充 = jump + mark，排在外框 + 輪廓之後
	items := qrMarkItems(defaultGalvoCalib(), req, vec)
	tail := items[len(items)-2*vec.HatchCount:]
	for i := 0; i < len(tail); i += 2 {
		if tail[i].mark || !tail[i+1].mark {
			t.Fatalf("hatch item %d must be jump+mark", i)
		}
	}
	prog := markProgram(items, 450)
	holds := 0
	for _, op := range prog {
		if op[0] == opHostHold {
			holds++
		}
	}
	t.Logf("20mm cross 0.08: %d H + %d V segments, %d ops, %d holds", hSegs, vSegs, len(prog), holds)
}

// HTTP：未指定 hatch_step_mm → 0.08 + 交叉；明確 0 → 僅外框；cross_hatch=0 → 僅水平
func TestQRHTTPHatchDefaults(t *testing.T) {
	get := func(u string) QRVectorRequest {
		return parseQRReqFromHTTP(httptest.NewRequest(http.MethodGet, u, nil))
	}
	post := func(body string) QRVectorRequest {
		return parseQRReqFromHTTP(httptest.NewRequest(http.MethodPost, "/api/qrcode/mark", strings.NewReader(body)))
	}
	if r := get("/api/qrcode/vector?text=A"); r.HatchStepMM != 0.08 || !r.crossHatchOn() {
		t.Fatalf("GET default: %+v", r)
	}
	if r := get("/api/qrcode/vector?text=A&hatch_step_mm=0"); r.HatchStepMM != 0 {
		t.Fatalf("GET hatch 0: %v", r.HatchStepMM)
	}
	if r := get("/api/qrcode/vector?text=A&cross_hatch=0"); r.crossHatchOn() {
		t.Fatal("cross_hatch=0 must disable vertical pass")
	}
	if r := post(`{"text":"A"}`); r.HatchStepMM != 0.08 || !r.crossHatchOn() {
		t.Fatalf("POST default: %+v", r)
	}
	if r := post(`{"text":"A","hatch_step_mm":0,"cross_hatch":false}`); r.HatchStepMM != 0 || r.crossHatchOn() {
		t.Fatalf("POST explicit: %+v", r)
	}
	if r := post(`{"text":"A","hatch_step_mm":0.05}`); r.HatchStepMM != 0.05 {
		t.Fatalf("POST 0.05: %v", r.HatchStepMM)
	}
}

// freq_khz → opSetPwmHalfPeriod(0x001e)：20000 / kHz，夾限 200..5000；未設定 = 1000 (20 kHz)
func TestPwmHalfPeriodFromFreq(t *testing.T) {
	for _, c := range []struct {
		khz  float64
		want uint16
	}{{0, 1000}, {-5, 1000}, {math.NaN(), 1000}, {20, 1000}, {4, 5000}, {100, 200}, {30, 667}, {50, 400}, {25, 800}, {2, 5000}, {200, 200}} {
		if got := pwmHalfPeriod(c.khz); got != c.want {
			t.Errorf("pwmHalfPeriod(%v) = %d, want %d", c.khz, got, c.want)
		}
	}
	// freq_word：原始半週期 word (預設 1000)；freq_khz 優先
	if markHalfPeriod(0, 0) != 1000 || markHalfPeriod(0, 1000) != 1000 || markHalfPeriod(0, 50) != 200 ||
		markHalfPeriod(0, 9000) != 5000 || markHalfPeriod(40, 1000) != 500 {
		t.Fatal("markHalfPeriod")
	}
	// markOn 把半週期送到 opSetPwmHalfPeriod
	d := newUsbLmcDriver("")
	r := &recorder{t: t}
	if err := d.markOn(r, 2048, pwmHalfPeriod(50), markProgram([]lmcItem{{x: 30000, y: 32768}, {mark: true, x: 31000, y: 32768}}, 450)); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, o := range r.ops {
		if o[0] == opSetPwmHalfPeriod {
			found = true
			if o[1] != 400 {
				t.Fatalf("opSetPwmHalfPeriod param = %d, want 400 (50 kHz)", o[1])
			}
		}
	}
	if !found {
		t.Fatal("opSetPwmHalfPeriod not sent")
	}
}

// speedWord 50..800 → 8..64 DAC/步 線性；30W 預設 S:250 / 380 / 450 必須產生不同步數，且步距一律 <= 64 DAC
func TestLMCMarkSpeedScaling(t *testing.T) {
	for _, c := range []struct {
		speed uint16
		want  float64
	}{{0, 8}, {50, 8}, {100, 8}, {250, 20}, {380, 30.4}, {450, 36}, {800, 64}, {2000, 64}} {
		if got := markStepDAC(c.speed); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("markStepDAC(%d) = %v, want %v", c.speed, got, c.want)
		}
	}
	c := defaultGalvoCalib()
	req := QRVectorRequest{Text: "LOT-2026-11-18-0001", SizeMM: 20, HatchStepMM: 0.08}
	vec := GenerateQRVector(req)
	items := qrMarkItems(c, req, vec)
	count := map[uint16]int{}
	for _, sp := range []uint16{250, 380, 450, 800} {
		prog := markProgram(items, sp)
		on, n := false, 0
		cur := [2]uint16{lmcCenter, lmcCenter}
		for i, op := range prog {
			switch op[0] {
			case opLaserSignalOn:
				on = true
			case opLaserSignalOff:
				on = false
			case opGotoXY:
				d := dist16(cur[0], cur[1], op[1], op[2])
				if on {
					if d > markMaxStepDAC+1 || d > markStepDAC(sp)+1 {
						t.Fatalf("S:%d op %d: mark step %.1f DAC exceeds %.1f", sp, i, d, markStepDAC(sp))
					}
					if d > 0 {
						n++
					}
				}
				cur = [2]uint16{op[1], op[2]}
			}
		}
		count[sp] = n
	}
	if !(count[250] > count[380] && count[380] > count[450] && count[450] > count[800]) {
		t.Fatalf("mark step counts must be distinct and decreasing: %v", count)
	}
	t.Logf("20mm QR moving mark steps: S:250=%d S:380=%d S:450=%d S:800=%d", count[250], count[380], count[450], count[800])
}

// ---------------------------------------------------------------------------
// F1 紅光外框：雕刻圖元最大寬 × 高 + 中心偏移；振鏡極性 LASER_MIRROR_X / LASER_MIRROR_Y
// ---------------------------------------------------------------------------

func TestPreviewRequestNormalizeBackwardCompat(t *testing.T) {
	cases := []struct {
		in           PreviewRequest
		w, h, ox, oy float64
		size         float64
		shape        string
	}{
		{PreviewRequest{SizeMM: 20}, 20, 20, 0, 0, 20, "square"},                               // 舊呼叫：只有 SizeMM
		{PreviewRequest{}, 15, 15, 0, 0, 15, "square"},                                         // SizeMM <= 0 → 15
		{PreviewRequest{Shape: "circle", SizeMM: 30, WidthMM: 50}, 30, 30, 0, 0, 30, "circle"}, // 只給寬 → 回退 SizeMM
		{PreviewRequest{WidthMM: 80, HeightMM: 40, OffsetXMM: 5, OffsetYMM: -3}, 80, 40, 5, -3, 80, "square"},
		{PreviewRequest{WidthMM: 200, HeightMM: 0.2, SizeMM: 9}, 110, 1, 0, 0, 110, "square"},                     // 寬高都 > 0 → 不回退 SizeMM，直接夾限
		{PreviewRequest{WidthMM: 200, HeightMM: 0.5}, 110, 1, 0, 0, 110, "square"},                                // 夾限 1..110
		{PreviewRequest{WidthMM: 80, HeightMM: 40, OffsetXMM: 30, OffsetYMM: -60}, 80, 40, 15, -35, 80, "square"}, // 外框不超出 ±55
	}
	for i, c := range cases {
		p := c.in.normalized()
		if !near(p.WidthMM, c.w, 1e-9) || !near(p.HeightMM, c.h, 1e-9) || !near(p.OffsetXMM, c.ox, 1e-9) ||
			!near(p.OffsetYMM, c.oy, 1e-9) || !near(p.SizeMM, c.size, 1e-9) || p.Shape != c.shape {
			t.Fatalf("case %d: %+v → %+v", i, c.in, p)
		}
		if math.Abs(p.OffsetXMM)+p.WidthMM/2 > markFieldMaxMM/2+1e-9 || math.Abs(p.OffsetYMM)+p.HeightMM/2 > markFieldMaxMM/2+1e-9 {
			t.Fatalf("case %d: frame leaves safe field: %+v", i, p)
		}
	}
	if sq := previewLoop(defaultGalvoCalib(), "square", 20); len(sq) != len(previewLoopRect(defaultGalvoCalib(), PreviewRequest{SizeMM: 20}.normalized())) {
		t.Fatal("SizeMM-only request must produce the legacy centred square")
	}
}

// 80 × 40 mm、中心 (+5, −3)：四角 = mmToGalvoDAC(ox ± hx, oy ± hy, 紅光)，X / Y DAC 跨距不對稱且比例 = 2:1，
// 中心偏移 = (5 × 1.02 + 1.0, −3 × 1.02 + 1.3) mm × 521.457 DAC/mm；水平邊步數依寬、垂直邊依高，轉角 10 ms 煞車。
func TestLMCPreviewRectAsymmetricSpansAndOffset(t *testing.T) {
	c := flatCalib()
	p := PreviewRequest{Shape: "square", WidthMM: 80, HeightMM: 40, OffsetXMM: 5, OffsetYMM: -3}.normalized()
	loop := previewLoopRect(c, p)
	nx, ny := len(previewProfile(80)), len(previewProfile(40))
	if nx <= ny || len(loop) != 2*nx+2*ny {
		t.Fatalf("edge steps nx=%d ny=%d len=%d", nx, ny, len(loop))
	}
	var corners [][2]uint16
	for _, pt := range loop {
		if pt.dwell == 10*time.Millisecond {
			corners = append(corners, [2]uint16{pt.x, pt.y})
		}
	}
	if len(corners) != 4 {
		t.Fatalf("corners with braking dwell = %d", len(corners))
	}
	for i, cm := range [][2]float64{{5 - 40, -3 + 20}, {5 + 40, -3 + 20}, {5 + 40, -3 - 20}, {5 - 40, -3 - 20}} {
		x, y := c.mmToGalvoDAC(cm[0], cm[1], true)
		if corners[i] != [2]uint16{x, y} {
			t.Fatalf("corner %d = %v, want %v", i, corners[i], [2]uint16{x, y})
		}
	}
	dpm, _ := c.DACPerMM(false)
	spanX := float64(corners[1][0]) - float64(corners[0][0])
	spanY := float64(corners[0][1]) - float64(corners[3][1])
	if !near(spanX, 80*1.02*dpm, 2) || !near(spanY, 40*1.02*dpm, 2) || !near(spanX/spanY, 2, 0.001) {
		t.Fatalf("spans X=%.0f Y=%.0f (want %.0f / %.0f)", spanX, spanY, 80*1.02*dpm, 40*1.02*dpm)
	}
	cx := (float64(corners[0][0])+float64(corners[1][0]))/2 - 32768
	cy := (float64(corners[0][1])+float64(corners[3][1]))/2 - 32768
	if !near(cx, (5*1.02+1.0)*dpm, 2) || !near(cy, (-3*1.02+1.3)*dpm, 2) {
		t.Fatalf("centre offset DAC = (%.0f, %.0f), want (%.0f, %.0f)", cx, cy, (5*1.02+1.0)*dpm, (-3*1.02+1.3)*dpm)
	}
	// 每條邊兩端加減速 (轉角處步距最小)：第一條水平邊、第一條垂直邊
	step := func(i int) float64 {
		a, b := loop[i], loop[i+1]
		return math.Hypot(float64(b.x)-float64(a.x), float64(b.y)-float64(a.y))
	}
	if !(step(0) < step(nx/2-1)/4 && step(nx-1) < step(nx/2-1)/4) {
		t.Fatal("horizontal edge has no ramp")
	}
	if !(step(nx) < step(nx+ny/2-1)/4 && step(nx+ny-1) < step(nx+ny/2-1)/4) {
		t.Fatal("vertical edge has no ramp")
	}
	// 圓 → 橢圓、十字 → 寬 / 高各自長度
	for _, shape := range []string{"circle", "cross"} {
		l := previewLoopRect(c, PreviewRequest{Shape: shape, WidthMM: 80, HeightMM: 40, OffsetXMM: 5, OffsetYMM: -3}.normalized())
		minX, maxX, minY, maxY := uint16(65535), uint16(0), uint16(65535), uint16(0)
		for _, pt := range l {
			minX, maxX = min(minX, pt.x), max(maxX, pt.x)
			minY, maxY = min(minY, pt.y), max(maxY, pt.y)
		}
		sx, sy := float64(maxX-minX), float64(maxY-minY)
		if !near(sx/sy, 2, 0.01) {
			t.Fatalf("%s span ratio = %.3f, want 2", shape, sx/sy)
		}
	}
}

// 預覽進行中再按 F1 (外框改變)：下一圈改走新外框，不中斷、不出光
func TestLMCPreviewSwapsFrameWhileRunning(t *testing.T) {
	d := newUsbLmcDriver("")
	d.previewEndUnix.Store(time.Now().Add(10 * time.Second).Unix())
	oldLoop := previewLoop(d.calib, "square", 10)
	newLoop := previewLoopRect(d.calib, PreviewRequest{WidthMM: 80, HeightMM: 40, OffsetXMM: 5, OffsetYMM: -3}.normalized())
	d.pendingLoop.Store(&newLoop)
	var corners [][2]uint16
	for _, pt := range newLoop {
		if pt.dwell > 0 {
			corners = append(corners, [2]uint16{pt.x, pt.y})
		}
	}
	r := &stopOnPos{recorder: recorder{t: t}, d: d, at: corners[2]}
	if err := d.runPreview(r, oldLoop); err != nil {
		t.Fatal(err)
	}
	seen := map[[2]uint16]bool{}
	for _, op := range r.ops {
		if op[0] == opGotoXY {
			seen[[2]uint16{op[1], op[2]}] = true
		}
		if op[0] == opEnableLaser || op[0] == opLaserSignalOn || op[0] == opIPGOpenMO {
			t.Fatalf("preview must not emit (op 0x%04X)", op[0])
		}
	}
	if !seen[corners[0]] || !seen[corners[1]] || !seen[corners[2]] {
		t.Fatal("new 80x40 frame corners not traced")
	}
	oldCorner := [2]uint16{oldLoop[len(oldLoop)/4].x, oldLoop[len(oldLoop)/4].y} // 舊方框第二個轉角：不應走到
	if seen[oldCorner] {
		t.Fatal("old frame still traced after swap")
	}
	if d.pendingLoop.Load() != nil {
		t.Fatal("pending frame must be consumed")
	}
	// 紅光：開 (舊框起點) → 換框前關 → 新框起點停穩後再開
	var ports []uint16
	for _, op := range r.ops {
		if op[0] == opWritePort {
			ports = append(ports, op[1])
		}
	}
	if len(ports) != 3 || ports[0] != outPortRedLight || ports[1] != outPortIdle || ports[2] != outPortRedLight {
		t.Fatalf("red-light port sequence during swap = %04X", ports)
	}
}

// 紅光只在振鏡停在外框起點後才開 (中心 → 起點不畫斜線)；結束時先關紅光再回中心
func TestLMCPreviewRedOnlyAtStart(t *testing.T) {
	d := newUsbLmcDriver("")
	d.calib.MirrorX = true
	d.previewEndUnix.Store(time.Now().Add(10 * time.Second).Unix())
	loop := previewLoop(d.calib, "square", 110)
	r := &stopOnPos{recorder: recorder{t: t}, d: d, at: [2]uint16{loop[len(loop)/2].x, loop[len(loop)/2].y}}
	if err := d.runPreview(r, loop); err != nil {
		t.Fatal(err)
	}
	d.previewFinish(r)
	iOn, iOff := -1, -1
	for i, op := range r.ops {
		if op[0] != opWritePort {
			continue
		}
		if op[1] == outPortRedLight && iOn < 0 {
			iOn = i
		} else if op[1] == outPortIdle && iOn >= 0 && iOff < 0 {
			iOff = i
		}
	}
	if iOn < cornerMinRepeats || iOff < iOn {
		t.Fatalf("red on at %d, off at %d", iOn, iOff)
	}
	for k := 1; k <= cornerMinRepeats; k++ { // 開紅光前：已在 loop[0] 停留 ≥ cornerMinRepeats 次
		if op := r.ops[iOn-k]; op[0] != opGotoXY || op[1] != loop[0].x || op[2] != loop[0].y {
			t.Fatalf("op %d before red-on = %v, want hold at start %+v", iOn-k, op, loop[0])
		}
	}
	if r.ops[iOff-1][0] != opResetList {
		t.Fatalf("red must switch off before returning to centre: %v", r.ops[iOff-1])
	}
	for _, op := range r.ops[iOff:] {
		if op[0] == opWritePort && op[1] == outPortRedLight {
			t.Fatal("red light re-enabled after finish")
		}
	}
}

type stopOnPos struct {
	recorder
	d  *UsbLmcDriver
	at [2]uint16
}

func (s *stopOnPos) cmd(op uint16, p ...uint16) (tagResult, error) {
	if op == opGotoXY && len(p) >= 2 && p[0] == s.at[0] && p[1] == s.at[1] {
		s.d.stopFlag.Store(true)
	}
	return s.recorder.cmd(op, p...)
}

// LASER_MIRROR_X / LASER_MIRROR_Y：對場中心鏡射 (x → 65536 − x / y → 65536 − y)，與 GALVONEGATE XOR，狀態回報實際生效值
func TestLMCMirrorEnvToggles(t *testing.T) {
	base := defaultGalvoCalib()
	x0, y0 := base.mmToGalvoDAC(12.5, 7.25, false)
	for _, tc := range []struct{ mx, my bool }{{true, false}, {false, true}, {true, true}} {
		c := base
		c.MirrorX, c.MirrorY = tc.mx, tc.my
		x, y := c.mmToGalvoDAC(12.5, 7.25, false)
		wantX, wantY := int(x0), int(y0)
		if tc.mx {
			wantX = 65536 - int(x0)
		}
		if tc.my {
			wantY = 65536 - int(y0)
		}
		if math.Abs(float64(int(x)-wantX)) > 1 || math.Abs(float64(int(y)-wantY)) > 1 {
			t.Fatalf("mirror %+v: (%d,%d) want (%d,%d)", tc, x, y, wantX, wantY)
		}
	}
	// GALVONEGATE0 = 1 且 LASER_MIRROR_X = 1 → 互相抵消
	c := base
	c.Negate0, c.MirrorX = 1, true
	if x, y := c.mmToGalvoDAC(12.5, 7.25, false); x != x0 || y != y0 {
		t.Fatalf("negate XOR mirror must cancel: (%d,%d) vs (%d,%d)", x, y, x0, y0)
	}

	t.Setenv(envMirrorX, "1")
	t.Setenv(envMirrorY, "")
	d := newUsbLmcDriver(t.TempDir())
	if !d.calib.MirrorX || d.calib.MirrorY {
		t.Fatalf("env not applied: %+v", d.calib)
	}
	var st BoardStatus
	loadMarkCfg7(t.TempDir(), &d.calib, &st) // GetStatus 重讀 markcfg7 也要保留 env 覆寫
	if !d.calib.MirrorX || !st.MirrorX || st.MirrorY {
		t.Fatalf("mirror lost after markcfg7 reload: calib=%v status=%v/%v", d.calib.MirrorX, st.MirrorX, st.MirrorY)
	}
	t.Setenv(envMirrorX, "0")
	if d2 := newUsbLmcDriver(t.TempDir()); d2.calib.MirrorX || d2.calib.MirrorY {
		t.Fatal("LASER_MIRROR_X=0 must not mirror")
	}
}

// 方向鏈：CAD (DXF, Y 向上) → ParseDXFToVector (Y 向下) → vectorMarkItems → DAC。
// 預設極性下 DAC 與 CAD 同向 (CAD +X → DAC +X、CAD +Y → DAC +Y，不鏡像)；SVG 上方 (y 小) → DAC +Y。
// LASER_MIRROR_X / Y 只翻轉對應軸。
func TestVectorOrientationDXFAndSVGNotMirrored(t *testing.T) {
	// 「L」形：豎筆在左、橫筆在下 (CAD 座標，Y 向上)；左上角 (0,30) 與右下角 (20,0)
	dxf := dxfDoc(4, ent("LWPOLYLINE", "90", "6", "70", "1",
		"10", "0", "20", "0", "10", "20", "20", "0", "10", "20", "20", "5",
		"10", "5", "20", "5", "10", "5", "20", "30", "10", "0", "20", "30"))
	res, err := ParseDXFToVector(strings.NewReader(dxf))
	if err != nil {
		t.Fatal(err)
	}
	req := VectorMarkRequest{WidthMM: res.WidthMM, HeightMM: res.HeightMM, Polylines: res.Polylines, OutlineOnly: true, ScaleX: 1, ScaleY: 1}
	dacOf := func(c GalvoCalib, cadX, cadY float64) [2]uint16 {
		x, y := c.mmToGalvoDAC(cadX-res.WidthMM/2, cadY-res.HeightMM/2, false)
		return [2]uint16{x, y}
	}
	for _, tc := range []struct{ mx, my bool }{{false, false}, {true, false}, {false, true}} {
		c := defaultGalvoCalib()
		c.MirrorX, c.MirrorY = tc.mx, tc.my
		items, err := vectorMarkItems(c, req)
		if err != nil {
			t.Fatal(err)
		}
		got := map[[2]uint16]bool{}
		for _, it := range items {
			got[[2]uint16{it.x, it.y}] = true
		}
		// 每個 CAD 頂點都必須落在「CAD 座標直接換算」的 DAC 上 (同向、不鏡像，除非 env 指定)
		for _, v := range [][2]float64{{0, 0}, {20, 0}, {20, 5}, {5, 5}, {5, 30}, {0, 30}} {
			if !got[dacOf(c, v[0], v[1])] {
				t.Fatalf("mirror %+v: CAD vertex %v not at expected DAC %v", tc, v, dacOf(c, v[0], v[1]))
			}
		}
		topLeft, bottomRight := dacOf(c, 0, 30), dacOf(c, 20, 0)
		if (topLeft[0] < bottomRight[0]) == tc.mx || (topLeft[1] > bottomRight[1]) == tc.my {
			t.Fatalf("mirror %+v: top-left %v vs bottom-right %v", tc, topLeft, bottomRight)
		}
	}
	// SVG / 編輯器座標 (左上原點、Y 向下)：上方的點 → DAC +Y、左方的點 → DAC −X
	svgReq := VectorMarkRequest{WidthMM: 20, HeightMM: 10, OutlineOnly: true, ScaleX: 1, ScaleY: 1,
		Polylines: []VectorPolyline{{Points: [][2]float64{{1, 1}, {19, 9}}}}}
	items, err := vectorMarkItems(defaultGalvoCalib(), svgReq)
	if err != nil {
		t.Fatal(err)
	}
	last := items[len(items)-1] // 失真補償啟用時中間有細分點，終點 = 最後一個項目
	if !(items[0].x < lmcCenter && items[0].y > lmcCenter && last.x > lmcCenter && last.y < lmcCenter) {
		t.Fatalf("SVG top-left → DAC (%d,%d), bottom-right → (%d,%d)", items[0].x, items[0].y, last.x, last.y)
	}
}

func TestQueueSizeLimit110(t *testing.T) {
	ok, bad := 110.0, 110.5
	if err := (queueParams{SizeMM: &ok}).validate(); err != nil {
		t.Fatalf("size 110 rejected: %v", err)
	}
	if err := (queueParams{SizeMM: &bad}).validate(); err == nil {
		t.Fatal("size 110.5 accepted")
	}
}

// ===== 2D 失真補償 (2026-11-29 現場 110 × 110 mm 實測) =====

// physFromDAC 測試用實體模型：DAC → 線性 mm (還原 Mode B 比例 / 反向) → 實測失真正向模型 → 實體 mm
func physFromDAC(c GalvoCalib, dx, dy uint16) (float64, float64) {
	s, h := c.effectiveScale(), c.halfField()
	nx := (float64(dx) - 32768) / (32767 * s)
	ny := (float64(dy) - 32768) / (32767 * s)
	if negX, negY := c.axisNegate(); negX || negY {
		if negX {
			nx = -nx
		}
		if negY {
			ny = -ny
		}
	}
	return c.distorForward(nx*h, ny*h)
}

// 預設係數 = 第二輪回推的正向模型：以 live 覆寫係數 (第二輪雕刻時) 的 prewarp 指令代入，重現現場量測
// 上下邊 109.5 mm、左右邊 108.0 mm (直線)、上邊中點比角落外凸 ≈ 1.0 mm
func TestDistorDefaultsReproduceShopFloor(t *testing.T) {
	c := defaultGalvoCalib()
	if !c.distorActive() || c.DistKxRad != 0.0089 || c.DistKxCross != 0.0226 || c.DistKyRad != 0.02273 || c.DistKyCross != -0.05116 {
		t.Fatalf("default coefficients %+v", c)
	}
	round2 := c
	round2.DistKxRad, round2.DistKxCross, round2.DistKyRad, round2.DistKyCross = 0.01363636, 0.02272727, 0.02272727, -0.03181818
	cx, cy := round2.prewarp(55, 55)
	if !near(2*cx, 106.20, 0.02) || !near(2*cy, 110.73, 0.02) {
		t.Fatalf("round-2 corner command = (%.3f, %.3f) mm", 2*cx, 2*cy)
	}
	px, py := c.distorForward(cx, cy)
	if !near(2*px, 109.5, 0.05) || !near(2*py, 108.0, 0.05) {
		t.Fatalf("model of round-2 frame: top/bottom %.3f (109.5), left/right %.3f (108.0)", 2*px, 2*py)
	}
	rx, _ := c.distorForward(round2.prewarp(55, 0))
	if !near(rx, px, 0.02) {
		t.Fatalf("round-2 right edge must be straight: mid %.3f vs corner %.3f", rx, px)
	}
	_, ty := c.distorForward(round2.prewarp(0, 55))
	if !near(ty-py, 1.0, 0.05) {
		t.Fatalf("round-2 top edge bulge = %.3f mm, want ≈ 1.0 (微凸)", ty-py)
	}
}

// 補償後 (含 DAC 四捨五入、LASER_MIRROR_X 開 / 關)：外框中點與角落的實體長寬 = 110.00 ± 0.05 mm；中心 ±10 mm 誤差 < 0.02 mm
func TestDistorPrewarpForwardModel110(t *testing.T) {
	for _, mx := range []bool{false, true} {
		c := defaultGalvoCalib()
		c.MirrorX = mx
		phys := func(x, y float64) (float64, float64) {
			dx, dy := mustDAC(c, x, y)
			return physFromDAC(c, dx, dy)
		}
		ax, _ := phys(55, 0)
		bx, _ := phys(-55, 0)
		cx, _ := phys(55, 55)
		dx, _ := phys(-55, 55)
		_, ay := phys(0, 55)
		_, by := phys(0, -55)
		_, cy := phys(55, 55)
		_, dy := phys(55, -55)
		for _, v := range []struct {
			name string
			w    float64
		}{{"X mid", ax - bx}, {"X corner", cx - dx}, {"Y mid", ay - by}, {"Y corner", cy - dy}} {
			if !near(v.w, 110, 0.05) {
				t.Fatalf("mirror_x=%v %s = %.4f mm, want 110.00 ± 0.05", mx, v.name, v.w)
			}
		}
		for _, p := range [][2]float64{{10, 0}, {-10, 0}, {0, 10}, {0, -10}} {
			x, y := phys(p[0], p[1])
			if !near(x, p[0], 0.02) || !near(y, p[1], 0.02) {
				t.Fatalf("mirror_x=%v centre point %v → (%.4f, %.4f)", mx, p, x, y)
			}
		}
		if x, y := c.prewarp(0, 0); x != 0 || y != 0 {
			t.Fatalf("prewarp must keep the origin: (%g, %g)", x, y)
		}
	}
}

func mustDAC(c GalvoCalib, x, y float64) (uint16, uint16) { return c.mmToGalvoDAC(x, y, false) }

// 110 × 110 mm 4 頂點外框：每邊細分 ≤ 4 mm、中點往補償方向彎、實體邊為直線；checkInField 以邏輯座標檢查 (不誤擋 pre-warp 後的角落)
func TestDistorSubdivided110FrameBowsCompensating(t *testing.T) {
	c := defaultGalvoCalib()
	c.MirrorX = true // 與 live 相同
	frame := []VectorPolyline{{Points: [][2]float64{{0, 0}, {110, 0}, {110, 110}, {0, 110}}, Closed: true}}
	req := VectorMarkRequest{WidthMM: 110, HeightMM: 110, OutlineOnly: true, Polylines: frame}
	items, err := vectorMarkItems(c, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1+4*28 || estimateVectorItems(req, vectorHatchSegments(req)) != len(items) {
		t.Fatalf("items = %d (want 1 + 4 × 28), estimate %d", len(items), estimateVectorItems(req, vectorHatchSegments(req)))
	}
	find := func(x, y float64) lmcItem {
		for _, it := range items {
			if near(it.lx, x, 1e-9) && near(it.ly, y, 1e-9) {
				return it
			}
		}
		t.Fatalf("no item at (%g, %g)", x, y)
		return lmcItem{}
	}
	for i := 1; i < len(items); i++ {
		a, b := items[i-1], items[i]
		if !b.mark || math.Hypot(b.lx-a.lx, b.ly-a.ly) > contourSubdivMM+1e-9 {
			t.Fatalf("item %d: step %.3f mm mark=%v", i, math.Hypot(b.lx-a.lx, b.ly-a.ly), b.mark)
		}
		corner := math.Abs(b.lx) == 55 && math.Abs(b.ly) == 55
		if b.pass == corner {
			t.Fatalf("item %d (%g, %g): pass=%v, corner=%v", i, b.lx, b.ly, b.pass, corner)
		}
	}
	// 預設模型：上 / 下邊角落 Y 外擴、中點內收 (抵消外凸)；左 / 右邊中點 X 比角落大 (角落 X 放大較多)
	off := func(v uint16) float64 { return math.Abs(float64(v) - 32768) }
	topMid, topCorner := find(0, 55), find(55, 55)
	if !(off(topMid.y) < off(topCorner.y)) {
		t.Fatalf("top edge: mid |y| %.0f must be below corner |y| %.0f DAC", off(topMid.y), off(topCorner.y))
	}
	rightMid := find(55, 0)
	if !(off(rightMid.x) > off(topCorner.x)) {
		t.Fatalf("right edge: mid |x| %.0f must exceed corner |x| %.0f DAC", off(rightMid.x), off(topCorner.x))
	}
	for _, it := range items { // 實體：上 / 下邊 y = ±55、左 / 右邊 x = ±55 (直線)
		px, py := physFromDAC(c, it.x, it.y)
		if math.Abs(it.ly) == 55 && !near(math.Abs(py), 55, 0.03) || math.Abs(it.lx) == 55 && !near(math.Abs(px), 55, 0.03) {
			t.Fatalf("edge point (%g, %g) lands at (%.3f, %.3f)", it.lx, it.ly, px, py)
		}
	}
	if err := checkInField(c, items); err != nil {
		t.Fatalf("110 mm frame rejected: %v", err)
	}
	req.ScaleX = 1.2
	big, err := vectorMarkItems(c, req)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkInField(c, big); err == nil {
		t.Fatal("110 mm × scale 1.2 not rejected")
	}
	if err := validateVectorMarkRequest(VectorMarkRequest{WidthMM: 110, HeightMM: 110, ScaleX: 1.2, Polylines: frame}); err == nil {
		t.Fatal("API accepts 110 mm × scale 1.2")
	}
	if err := validateVectorMarkRequest(VectorMarkRequest{WidthMM: 110.5, HeightMM: 10, Polylines: frame}); err == nil {
		t.Fatal("API accepts 110.5 mm")
	}
	if p := shapeMarkItems(c, MarkRequest{Shape: "square", SizeMM: 110}); len(p.items) != 1+4*28 || checkInField(c, p.items) != nil {
		t.Fatalf("110 mm shape square: %d items, field %v", len(p.items), checkInField(c, p.items))
	}
	if p := shapeMarkItems(c, MarkRequest{Shape: "square", SizeMM: 110, ScaleX: 1.2}); checkInField(c, p.items) == nil {
		t.Fatal("110 mm shape × scale 1.2 not rejected")
	}
}

// 細分中間點不做頂點停留：pass 點在程式中只出現一次，頂點仍有 markDwell 重複
func TestDistorPassPointsNoDwell(t *testing.T) {
	c := defaultGalvoCalib()
	b := &itemBuilder{c: c}
	b.jump(-20, 30)
	b.markTo(20, 30, contourSubdivMM)
	if len(b.items) != 1+10 {
		t.Fatalf("items = %d", len(b.items))
	}
	prog := markProgram(b.items, 450)
	count := func(x, y uint16) int {
		n := 0
		for _, op := range prog {
			if op[0] == opGotoXY && op[1] == x && op[2] == y {
				n++
			}
		}
		return n
	}
	for _, it := range b.items[1 : len(b.items)-1] {
		if !it.pass || count(it.x, it.y) != 1 {
			t.Fatalf("pass point %+v appears %d times", it, count(it.x, it.y))
		}
	}
	end := b.items[len(b.items)-1]
	if end.pass || count(end.x, end.y) < markDwell {
		t.Fatalf("end vertex %+v appears %d times", end, count(end.x, end.y))
	}
}

// 紅光偏移在硬體振鏡座標：LASER_MIRROR_X 翻轉圖面 X，但 REDLIGHTOFFSETX 的 DAC 方向不變 (舊版會反向 → 整框偏 2 × 1.0 mm)
func TestDistorRedLightOffsetMirrorInvariant(t *testing.T) {
	dpm, _ := flatCalib().DACPerMM(false)
	for _, mirrorY := range []bool{false, true} {
		var off [2][2]float64
		var dir [2]float64
		for i, mx := range []bool{false, true} {
			c := defaultGalvoCalib()
			c.MirrorX, c.MirrorY = mx, mirrorY
			x0, y0 := c.mmToGalvoDAC(0, 0, true)
			x1, _ := c.mmToGalvoDAC(20, 0, true)
			off[i] = [2]float64{float64(x0) - 32768, float64(y0) - 32768}
			dir[i] = float64(x1) - float64(x0)
		}
		if off[0] != off[1] || !near(off[0][0], 1.0*dpm, 1) || !near(off[0][1], 1.3*dpm, 1) {
			t.Fatalf("mirror_y=%v: red offset DAC must not flip with MirrorX: %v vs %v (want %.0f / %.0f)", mirrorY, off[0], off[1], 1.0*dpm, 1.3*dpm)
		}
		if !(dir[0] > 0 && dir[1] < 0) {
			t.Fatalf("graphic +X must flip with MirrorX: %v", dir)
		}
	}
	// MirrorX = MirrorY = false：與舊公式 (先加偏移再換算) 完全相同 → 未鏡像的機台行為不變
	c := flatCalib()
	for _, p := range [][2]float64{{0, 0}, {30, -20}, {-55, 55}} {
		x, y := c.mmToGalvoDAC(p[0], p[1], true)
		s, h := c.effectiveScale(), c.halfField()
		ox := 32768 + (p[0]*c.RedScaleX+c.RedOffsetX)/h*32767*s
		oy := 32768 + (p[1]*c.RedScaleY+c.RedOffsetY)/h*32767*s
		if !near(float64(x), ox, 0.51) || !near(float64(y), oy, 0.51) {
			t.Fatalf("unmirrored red (%v) = (%d,%d), old formula (%.1f,%.1f)", p, x, y, ox, oy)
		}
	}
	// 110 × 110 mm 紅光外框 (含失真補償 + 比例 + 偏移) 不被 DAC 夾限，轉角 = 同一 mmToGalvoDAC
	live := defaultGalvoCalib()
	live.MirrorX = true
	loop := previewLoopRect(live, PreviewRequest{WidthMM: 110, HeightMM: 110}.normalized())
	var corners [][2]uint16
	for _, pt := range loop {
		if pt.x == 0 || pt.y == 0 || pt.x == 65535 || pt.y == 65535 {
			t.Fatalf("110 mm red frame clipped at %+v", pt)
		}
		if pt.dwell == 10*time.Millisecond {
			corners = append(corners, [2]uint16{pt.x, pt.y})
		}
	}
	for i, cm := range [][2]float64{{-55, 55}, {55, 55}, {55, -55}, {-55, -55}} {
		if x, y := live.mmToGalvoDAC(cm[0], cm[1], true); len(corners) != 4 || corners[i] != [2]uint16{x, y} {
			t.Fatalf("red corner %d = %v, want (%d,%d)", i, corners, x, y)
		}
	}
}

// LASER_DISTOR_* / LASER_RED_* env 覆寫：在 markcfg7 之後套用，GetStatus 重讀 markcfg7 也保留；無效值忽略並回報
func TestCalibEnvOverridesPersistAcrossReload(t *testing.T) {
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, "plug"), 0o755)
	cfg := "[LMC_CFG]\r\nFIELDSIZE=1.100000e+002\r\nREDLIGHTOFFSETX=1.000000e+000\r\nREDLIGHTOFFSETY=1.300000e+000\r\nREDLIGHTSCALE=1.020000e+000\r\nREDLIGHTSCALEY=1.020000e+000\r\n"
	if err := os.WriteFile(filepath.Join(dir, "plug", "markcfg7"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envDistorKxRad, "0.01")
	t.Setenv(envDistorKxCross, "-0.02")
	t.Setenv(envDistorKyRad, "0.03")
	t.Setenv(envDistorKyCross, "0.004")
	t.Setenv(envRedOffsetX, "-0.5")
	t.Setenv(envRedOffsetY, "0.7")
	t.Setenv(envRedScaleX, "1.01")
	t.Setenv(envRedScaleY, "abc") // 無效 → 保留 markcfg7 的 1.02
	d := newUsbLmcDriver(dir)
	check := func(stage string, c GalvoCalib, st *BoardStatus) {
		if c.DistKxRad != 0.01 || c.DistKxCross != -0.02 || c.DistKyRad != 0.03 || c.DistKyCross != 0.004 ||
			c.RedOffsetX != -0.5 || c.RedOffsetY != 0.7 || c.RedScaleX != 1.01 || c.RedScaleY != 1.02 {
			t.Fatalf("%s: calib %+v", stage, c)
		}
		if len(c.EnvOverrides) != 8 || !strings.Contains(strings.Join(c.EnvOverrides, ";"), envRedScaleY+"=abc (無效") {
			t.Fatalf("%s: overrides %v", stage, c.EnvOverrides)
		}
		if st != nil && (!st.DistorActive || st.DistorKxRad != 0.01 || st.RedOffsetXMM != -0.5 || st.RedScaleY != 1.02 ||
			len(st.CalibEnv) != 8 || !strings.HasPrefix(st.FieldSizeMM, "110x110mm") || !strings.Contains(st.FieldSizeMM, "2D 失真補償 啟用")) {
			t.Fatalf("%s: status %+v", stage, st)
		}
	}
	check("init", d.calib, nil)
	var st BoardStatus
	loadMarkCfg7(dir, &d.calib, &st) // = GetStatus 重讀
	check("reload", d.calib, &st)

	for _, k := range []string{envDistorKxRad, envDistorKxCross, envDistorKyRad, envDistorKyCross} {
		t.Setenv(k, "0")
	}
	var st2 BoardStatus
	loadMarkCfg7(dir, &d.calib, &st2)
	if d.calib.distorActive() || st2.DistorActive || !strings.Contains(st2.FieldSizeMM, "2D 失真補償 關閉") {
		t.Fatalf("all-zero env must disable compensation: %+v", st2)
	}
}
