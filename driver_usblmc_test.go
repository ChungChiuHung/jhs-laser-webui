//go:build !windows

package main

import (
	"encoding/binary"
	"fmt"
	"math"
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

func TestLMCCalibCenterAndAspect(t *testing.T) {
	c := defaultGalvoCalib()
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
	c := defaultGalvoCalib()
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

func TestLMCPreviewSquareSCurveCorners(t *testing.T) {
	c := defaultGalvoCalib()
	for _, size := range []float64{10, 40, 90} {
		loop := previewLoop(c, "square", size)
		n := previewEdgeSteps(size)
		if n < 24 || n > 48 || n != clampInt(int(math.Round(size*0.7)), 24, 48) || len(loop) != 4*n {
			t.Fatalf("size %.0f: N=%d len=%d", size, n, len(loop))
		}
		half := size / 2
		corners := 0
		for _, cm := range [][2]float64{{-half, half}, {half, half}, {half, -half}, {-half, -half}} {
			x, y := c.mmToGalvoDAC(cm[0], cm[1], true)
			for _, p := range loop {
				if p.x == x && p.y == y && p.dwell == 10*time.Millisecond {
					corners++
				}
			}
		}
		if corners != 4 {
			t.Fatalf("size %.0f: corners with braking dwell = %d", size, corners)
		}
		// 雙餘弦 S 曲線：第一條邊開頭 / 結尾步距最小，中段最大 (轉角處速度 → 0)
		step := func(i int) float64 {
			a, b := loop[i], loop[i+1]
			return math.Hypot(float64(b.x)-float64(a.x), float64(b.y)-float64(a.y))
		}
		first, mid, last := step(0), step(n/2-1), step(n-1)
		if !(first < mid/4 && last < mid/4) {
			t.Fatalf("size %.0f: not an S-curve: first=%.0f mid=%.0f last=%.0f", size, first, mid, last)
		}
	}
	if previewCornerDwell(10) != 10*time.Millisecond || previewCornerDwell(90) != 10*time.Millisecond {
		t.Fatal("corner dwell must be 10ms")
	}
	if math.Abs(doubleCosine(0.5)-0.5) > 1e-12 || doubleCosine(1) != 1 || math.Abs(doubleCosine(0.1)-(1-math.Cos((1-math.Cos(0.1*math.Pi))/2*math.Pi))/2) > 1e-12 {
		t.Fatal("doubleCosine formula mismatch")
	}
	for _, shape := range []string{"circle", "cross"} {
		l := previewLoop(c, shape, 20)
		if shape == "circle" && (len(l) < 72 || len(l) > 96) {
			t.Fatalf("circle points = %d", len(l))
		}
		if shape == "cross" {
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
	if !hasPrefix(ops, opReset, opSetControlMode, opResetList, opWritePort) || r.ops[3][1] != outPortRedLight {
		t.Fatalf("preview setup = %04X", ops)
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
		case opGotoXY:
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
	if err := d.markOn(r, p.powerWord, markProgram(p.items, p.speedWord)); err != nil {
		t.Fatal(err)
	}
	ops := r.opcodes()
	if !hasPrefix(ops, opReset, opEnableLaser, opSetControlMode, opResetList, opWriteAnalogPort1,
		opSetPwmHalfPeriod, opSetPwmPulseWidth, opWritePort, opIPGOpenMO) || r.ops[4][1] != 2048 || r.ops[8][1] != 1 {
		t.Fatalf("mark setup = %04X", ops[:9])
	}
	tail := ops[len(ops)-6:]
	want := []uint16{opLaserSignalOff, opIPGOpenMO, opDisableLaser, opGotoXY, opSetStandby, opWritePort}
	if !hasPrefix(tail, want...) || r.ops[len(r.ops)-5][1] != 0 {
		t.Fatalf("mark finish = %04X", tail)
	}

	// USB 錯誤中途發生：仍必須送完整收尾 (雷射關、MO 關)
	r2 := &recorder{t: t, fail: opLaserSignalOn}
	if err := d.markOn(r2, p.powerWord, markProgram(p.items, p.speedWord)); err == nil {
		t.Fatal("expected error")
	}
	if !hasPrefix(r2.opcodes()[len(r2.ops)-6:], want...) {
		t.Fatalf("abort finish = %04X", r2.opcodes())
	}
}
