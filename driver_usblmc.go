//go:build !windows

package main

// BJJCZ USBLMCV4 (VID 0x9588 / PID 0x9899) 原生 Linux usbfs 驅動 (純 Go，CGO_ENABLED=0)。
//
// 協定：只使用 12-byte 直接指令 (對應 LMCMIO.dll MIO_Cmd)：
//   6 × uint16 LE {cmd, p1, p2, p3, p4, p5} → Bulk OUT EP 0x02，
//   回應 8 bytes (4 × uint16 LE) ← Bulk IN EP 0x88，依序填入 tagResult v0..v3。
//   每個回應的第 4 個 word (v3) 是控制卡狀態字 (就緒 = 0x0220)。
//
// 不送 3072-byte 清單封包 / opExecuteList(0x0005)：
//   LMCMIO.dll 的 MIO_WriteCmdBuf (0x100023C0) 是經 IOCTL 0x99982018 交給 Windows .sys 驅動處理，
//   直接把 3072 bytes bulk 寫到 EP 0x01/0x02 再 ExecuteList 會讓控制卡卡在 0x0226，之後 GotoXY 全部無效。
//   0x0226 以 opReset(0x0003) + opResetList(0x0012) 清回 0x0220 (MIO_Reset 0x10001670 反組譯)。
//   振鏡移動、紅光預覽、雕刻全部改由主機端逐點送 opGotoXY(0x000d) 插值完成。
//
// 每次操作都在 d.mu 內開啟 → claim → 釋放 → 關閉 /dev/bus/usb/BBB/DDD，與 driver_windows.go 的
// Open/Close 生命週期一致，多個 container 不會長期鎖住同一張控制卡。
//
// 安全鎖：實體出光 (ExecuteLaserMark / ExecuteQRCodeMark / ExecuteVectorMark) 預設拒絕，
// 必須設定環境變數 LASER_USB_ALLOW_EMISSION=1 才會送出 EnableLaser / MO 開啟 / LaserSignalOn。
// 狀態讀取、紅光預覽、振鏡移動、IO 輸出不受此鎖限制 (這些路徑從不送 0x0004 / 0x000f / 0x0033)。

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	lmcVID       = 0x9588
	lmcPID       = 0x9899
	lmcEpOut     = 0x02
	lmcEpIn      = 0x88
	lmcInterface = 0

	lmcCmdTimeoutMs = 1000
	lmcClaimWait    = 1500 * time.Millisecond

	lmcReadyState = 0x0220 // 閒置 / 就緒狀態字
	lmcCenter     = 0x8000

	// 12-byte 直接指令 opcode (LMCMIO.dll 反組譯 + 實機驗證)
	opGetState          = 0x0000
	opDisableLaser      = 0x0002
	opReset             = 0x0003 // 清除 0x0226 → 0x0220
	opEnableLaser       = 0x0004
	opSetPwmPulseWidth  = 0x0006
	opGetVersion        = 0x0007
	opGetSerialNo       = 0x0009
	opGetListStatus     = 0x000a
	opGetPositionXY     = 0x000c
	opGotoXY            = 0x000d
	opLaserSignalOff    = 0x000e
	opLaserSignalOn     = 0x000f
	opResetList         = 0x0012
	opSetControlMode    = 0x0016
	opSetDelayMode      = 0x0017
	opSetMaxPolyDelay   = 0x0018
	opSetFirstPulseKill = 0x001a
	opSetLaserMode      = 0x001b
	opSetTiming         = 0x001c
	opSetStandby        = 0x001d
	opSetPwmHalfPeriod  = 0x001e
	opStopExecute       = 0x001f
	opWritePort         = 0x0021
	opWriteAnalogPort1  = 0x0022
	opReadPort          = 0x0025
	opIPGOpenMO         = 0x0033
	opSetFpkParam       = 0x0062
	opGetChipID         = 0x0066
	opForbiddenExecList = 0x0005 // 禁止送出 (會鎖死在 0x0226)，僅供測試檢查
	opHostHold          = 0xF0D0 // 主機端虛擬指令 {x, y, dwellUs, minRepeats}：持續送 opGotoXY(x, y)，絕不送到控制卡

	outPortIdle     = 0x0010 // Out4 閒置
	outPortRedLight = 0x0110 // Out4 + 紅光

	envAllowEmission = "LASER_USB_ALLOW_EMISSION"
)

var errLMCNotFound = errors.New("未偵測到 BJJCZ USBLMCV4 (9588:9899) 控制卡 (請確認 USB 連線與 container 的 /dev/bus/usb passthrough)")

type tagResult struct {
	v0, v1, v2, v3, v4, v5, v6, v7 uint16
}

func (r tagResult) String() string {
	return fmt.Sprintf("%04X %04X %04X %04X", r.v0, r.v1, r.v2, r.v3)
}

// GalvoCalib 儲存從 plug/markcfg7 讀取的出廠光學幾何校正參數 (與 driver_windows.go 相同)
type GalvoCalib struct {
	FieldSizeMM  float64
	GalvoXSwap   float64
	Aspect0      float64
	Aspect1      float64
	Distor0      float64
	Distor1      float64
	HorVer0      float64
	HorVer1      float64
	TrapeDistor0 float64
	TrapeDistor1 float64
	Negate0      float64
	Negate1      float64
	RedOffsetX   float64
	RedOffsetY   float64
	RedScaleX    float64
	RedScaleY    float64
	// MirrorX / MirrorY：LASER_MIRROR_X / LASER_MIRROR_Y 實機極性覆寫 (不來自 markcfg7，GetStatus 重讀 markcfg7 時保留)
	MirrorX bool
	MirrorY bool
	// 實測 2D 振鏡 + F-theta 失真正向模型（邏輯 mm → 未補償時的實體 mm，u = x / halfField、v = y / halfField）：
	//   實體 X = x·(1 + DistKxRad·u² + DistKxCross·v²)、實體 Y = y·(1 + DistKyRad·v² + DistKyCross·u²)
	// mmToGalvoDAC 以定點迭代求反函數 (prewarp) → 實體位置 = 指令位置；四個係數全 0 = 不補償。
	// 不來自 markcfg7 (EzCad GALVODISTOR 仍不套用)；LASER_DISTOR_* env 可覆寫 (applyCalibEnv)。
	DistKxRad   float64
	DistKxCross float64
	DistKyRad   float64
	DistKyCross float64
	// EnvOverrides 生效中 (或無效被忽略) 的 LASER_DISTOR_* / LASER_RED_* 覆寫，/api/status 顯示
	EnvOverrides []string
}

// 2D 失真正向係數預設值 (110 × 110 mm，第二輪實測回推，2026-11-29)：
//   - 第一輪 (74d7e53c、未補償)：中線 X 111.5 / Y 112.5 mm；角落讀值以「上下邊 114.0、左右邊 109.0」解讀 →
//     live env 覆寫 Kx +0.013636/+0.022727、Ky +0.022727/−0.031818 (84ea9c57)。
//   - 第二輪 (上述覆寫雕刻 110 mm 外框)：上下邊 109.5 mm (微凸)、左右邊 108.0 mm (肉眼為直線)、中心十字不變。
//     覆寫模型的角落指令 = (±53.10, ±55.37) mm；本組係數重算該指令的實體落點 = 109.52 / 108.00 mm，
//     右邊中點與角落 X 相差 < 0.01 mm (直線)，上邊中點比角落外凸 1.0 mm (= 現場「微凸」)。
//   - 第二輪未量 Y 中線 → 假設維持 110 mm (KyRad 沿用 +0.02273)；未經第三輪實測前，外緣誤差以模型為準、非實體驗證。
const (
	distorDefKxRad   = 0.0089
	distorDefKxCross = 0.0226
	distorDefKyRad   = 0.02273
	distorDefKyCross = -0.05116
)

func defaultGalvoCalib() GalvoCalib {
	return GalvoCalib{
		FieldSizeMM:  110.0,
		GalvoXSwap:   1,
		Aspect0:      83.684,
		Aspect1:      91.371,
		Distor0:      0.975,
		Distor1:      1.050,
		HorVer0:      1.000,
		HorVer1:      1.008,
		TrapeDistor0: 1.003,
		TrapeDistor1: 1.002,
		RedOffsetX:   1.0,
		RedOffsetY:   1.3,
		RedScaleX:    1.02,
		RedScaleY:    1.02,
		DistKxRad:    distorDefKxRad,
		DistKxCross:  distorDefKxCross,
		DistKyRad:    distorDefKyRad,
		DistKyCross:  distorDefKyCross,
	}
}

func (c GalvoCalib) distorActive() bool {
	return c.DistKxRad != 0 || c.DistKxCross != 0 || c.DistKyRad != 0 || c.DistKyCross != 0
}

// distorForward 失真正向模型：未補償指令 (x, y) mm → 實體落點 mm (單元測試 / prewarp 共用)
func (c GalvoCalib) distorForward(x, y float64) (float64, float64) {
	h := c.halfField()
	u, v := x/h, y/h
	return x * (1 + c.DistKxRad*u*u + c.DistKxCross*v*v), y * (1 + c.DistKyRad*v*v + c.DistKyCross*u*u)
}

// prewarp 失真反函數：求指令 (cx, cy) 使 distorForward(cx, cy) = (x, y)。
// 定點迭代 (失真 < 5% → 收斂很快，110 mm 角落 < 10 次達 1e-9 mm)；中心附近幾乎不變 (Mode B 中心比例維持)。
func (c GalvoCalib) prewarp(x, y float64) (float64, float64) {
	if !c.distorActive() {
		return x, y
	}
	h := c.halfField()
	cx, cy := x, y
	for i := 0; i < 30; i++ {
		u, v := cx/h, cy/h
		nx := x / (1 + c.DistKxRad*u*u + c.DistKxCross*v*v)
		ny := y / (1 + c.DistKyRad*v*v + c.DistKyCross*u*u)
		done := math.Abs(nx-cx) < 1e-9 && math.Abs(ny-cy) < 1e-9
		cx, cy = nx, ny
		if done {
			break
		}
	}
	return cx, cy
}

func (c GalvoCalib) halfField() float64 {
	if c.FieldSizeMM/2.0 <= 0 {
		return 55.0
	}
	return c.FieldSizeMM / 2.0
}

// effectiveScale Mode B 對稱比例：(Aspect0 + Aspect1) / 2 / 100 (markcfg7 預設 = 0.875275)，X / Y 共用。
// Linux 直接指令模式沒有上傳 EzCad 的 65×65 MIO_WriteCorTable 硬體 LUT，實體振鏡光學 X / Y 對稱；
// 直接套不對稱的 Aspect0 = 83.684 / Aspect1 = 91.371 會讓 Y 比 X 多拉長 9.2% (實機 60 mm A/B 測試確認)。
func (c GalvoCalib) effectiveScale() float64 {
	if c.Aspect0 > 0 && c.Aspect1 > 0 {
		return (c.Aspect0 + c.Aspect1) / 2.0 / 100.0
	}
	return (83.684 + 91.371) / 2.0 / 100.0
}

// DACPerMM 每 mm 對應的 DAC 數 (X / Y 對稱 = 32767 × effectiveScale / halfField；紅光再乘 REDLIGHTSCALE)
func (c GalvoCalib) DACPerMM(isRedLight bool) (float64, float64) {
	x := 32767.0 * c.effectiveScale() / c.halfField()
	y := x
	if isRedLight {
		x *= c.RedScaleX
		y *= c.RedScaleY
	}
	return x, y
}

// axisNegate 實際生效的軸向反轉：markcfg7 GALVONEGATE0/1 XOR LASER_MIRROR_X/Y。
// 舊版只看 GALVONEGATE (= 0/0) → DAC +X = 圖面右、DAC +Y = 圖面上，與 EzCad 擷取封包的「邏輯」DAC 相同；
// 但 EzCad 的 DAC 之後還經過控制卡上的 65×65 校正表 (Linux 直接指令模式不上傳)，實機極性從未用非對稱圖形驗證過
// (先前實機檢查只有置中方框 / 圓 / 十字，鏡像後外觀不變) → 由 LASER_MIRROR_X / LASER_MIRROR_Y 在現場修正。
func (c GalvoCalib) axisNegate() (bool, bool) {
	return (int(math.Round(c.Negate0)) == 1) != c.MirrorX, (int(math.Round(c.Negate1)) == 1) != c.MirrorY
}

// galvoRawDAC mm → 振鏡 DAC (未夾限、未四捨五入)：
//  1. prewarp：實測 2D 失真反函數 (雷射與紅光經過同一組振鏡 / 場鏡，兩者都套用)
//  2. 紅光：× REDLIGHTSCALE / REDLIGHTSCALEY
//  3. Mode B 對稱比例 (X / Y 共用 effectiveScale) + 反向 (GALVONEGATE XOR LASER_MIRROR_X/Y)
//  4. 紅光：+ REDLIGHTOFFSETX / Y —— markcfg7 的硬體振鏡座標，只受 GALVONEGATE 影響；
//     LASER_MIRROR_X/Y 只翻轉圖面座標、不翻轉偏移 (舊版先加偏移再鏡像 → MIRROR_X=1 時紅光整框右移 2 × 1.0 mm)
//
// GALVODISTOR / GALVOHORVER / GALVOTRAPEDISTOR 只解析顯示、不在主機端套用。
func (c GalvoCalib) galvoRawDAC(xMM, yMM float64, isRedLight bool) (float64, float64) {
	cx, cy := c.prewarp(xMM, yMM)
	if isRedLight {
		cx *= c.RedScaleX
		cy *= c.RedScaleY
	}
	h := c.halfField()
	nx, ny := cx/h, cy/h
	negX, negY := c.axisNegate()
	if negX {
		nx = -nx
	}
	if negY {
		ny = -ny
	}
	if isRedLight {
		ox, oy := c.RedOffsetX/h, c.RedOffsetY/h
		if int(math.Round(c.Negate0)) == 1 {
			ox = -ox
		}
		if int(math.Round(c.Negate1)) == 1 {
			oy = -oy
		}
		nx += ox
		ny += oy
	}
	s := c.effectiveScale()
	return 32768.0 + nx*32767.0*s, 32768.0 + ny*32767.0*s
}

// mmToGalvoDAC = galvoRawDAC 夾限 0..65535 + 四捨五入。
// 實機驗證：中心 20 mm 十字 ≈ 1:1 (基礎 521.457 DAC/mm、紅光 531.886 DAC/mm)；110 mm 外框依實測失真補償。
func (c GalvoCalib) mmToGalvoDAC(xMM, yMM float64, isRedLight bool) (uint16, uint16) {
	dacX, dacY := c.galvoRawDAC(xMM, yMM, isRedLight)
	return uint16(math.Round(math.Max(0, math.Min(65535, dacX)))), uint16(math.Round(math.Max(0, math.Min(65535, dacY))))
}

// LASER_DISTOR_* / LASER_RED_* env：覆寫失真係數 / 紅光比例與偏移 (在 markcfg7 之後套用，GetStatus 重讀也保留)
const (
	envDistorKxRad   = "LASER_DISTOR_KX_RAD"
	envDistorKxCross = "LASER_DISTOR_KX_CROSS"
	envDistorKyRad   = "LASER_DISTOR_KY_RAD"
	envDistorKyCross = "LASER_DISTOR_KY_CROSS"
	envRedOffsetX    = "LASER_RED_OFFSET_X_MM"
	envRedOffsetY    = "LASER_RED_OFFSET_Y_MM"
	envRedScaleX     = "LASER_RED_SCALE_X"
	envRedScaleY     = "LASER_RED_SCALE_Y"
)

// applyCalibEnv 套用有效的覆寫；空白 = 不覆寫；無法解析或超出範圍 = 忽略並記在 EnvOverrides (「無效」)
func applyCalibEnv(c *GalvoCalib) {
	specs := []struct {
		name   string
		dst    *float64
		lo, hi float64
	}{
		{envDistorKxRad, &c.DistKxRad, -0.1, 0.1},
		{envDistorKxCross, &c.DistKxCross, -0.1, 0.1},
		{envDistorKyRad, &c.DistKyRad, -0.1, 0.1},
		{envDistorKyCross, &c.DistKyCross, -0.1, 0.1},
		{envRedOffsetX, &c.RedOffsetX, -10, 10},
		{envRedOffsetY, &c.RedOffsetY, -10, 10},
		{envRedScaleX, &c.RedScaleX, 0.8, 1.2},
		{envRedScaleY, &c.RedScaleY, 0.8, 1.2},
	}
	c.EnvOverrides = nil
	for _, s := range specs {
		raw := strings.TrimSpace(os.Getenv(s.name))
		if raw == "" {
			continue
		}
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || math.IsNaN(v) || v < s.lo || v > s.hi {
			c.EnvOverrides = append(c.EnvOverrides, fmt.Sprintf("%s=%s (無效，忽略；範圍 %g..%g)", s.name, raw, s.lo, s.hi))
			continue
		}
		*s.dst = v
		c.EnvOverrides = append(c.EnvOverrides, fmt.Sprintf("%s=%g", s.name, v))
	}
}

// calibSummary /api/status field_size_mm 摘要 (開頭固定 "<FIELD>x<FIELD>mm")
func calibSummary(c GalvoCalib) string {
	dist := "2D 失真補償 關閉"
	if c.distorActive() {
		dist = fmt.Sprintf("2D 失真補償 啟用 Kx %+.4f/%+.4f Ky %+.4f/%+.4f", c.DistKxRad, c.DistKxCross, c.DistKyRad, c.DistKyCross)
	}
	return fmt.Sprintf("%gx%gmm [Aspect X:%.2f / Y:%.2f → Mode B 對稱 %.4f | %s | 紅光 ×%.3f/%.3f 偏移 %+.2f/%+.2f mm (硬體座標) | EzCad Distor:%.3f/%.3f 不套用]",
		c.FieldSizeMM, c.FieldSizeMM, c.Aspect0, c.Aspect1, c.effectiveScale(), dist, c.RedScaleX, c.RedScaleY, c.RedOffsetX, c.RedOffsetY, c.Distor0, c.Distor1)
}

// loadMarkCfg7 與 driver_windows.go 的 readMarkCfg7 相同：檔案不存在時保留預設校正值
func loadMarkCfg7(dir string, c *GalvoCalib, status *BoardStatus) {
	f, err := os.Open(filepath.Join(dir, "plug", "markcfg7"))
	if err != nil {
		status.CfgLoaded = false
		applyCalibEnv(c)
		fillCalibStatus(*c, status)
		return
	}
	defer f.Close()
	parseVal := func(line, prefix string, target *float64) {
		if strings.HasPrefix(line, prefix) {
			if v, err := strconv.ParseFloat(strings.TrimPrefix(line, prefix), 64); err == nil {
				*target = v
			}
		}
	}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "TOTALPARTNUM=") {
			status.TotalParts = strings.TrimPrefix(line, "TOTALPARTNUM=")
		} else if strings.HasPrefix(line, "MARKTOTALTIME=") {
			status.TotalTimeSec = strings.TrimPrefix(line, "MARKTOTALTIME=")
		}
		parseVal(line, "FIELDSIZE=", &c.FieldSizeMM)
		parseVal(line, "GALVOX=", &c.GalvoXSwap)
		parseVal(line, "GALVONEGATE0=", &c.Negate0)
		parseVal(line, "GALVONEGATE1=", &c.Negate1)
		parseVal(line, "GALVOASPECT0=", &c.Aspect0)
		parseVal(line, "GALVOASPECT1=", &c.Aspect1)
		parseVal(line, "GALVODISTOR0=", &c.Distor0)
		parseVal(line, "GALVODISTOR1=", &c.Distor1)
		parseVal(line, "GALVOHORVER0=", &c.HorVer0)
		parseVal(line, "GALVOHORVER1=", &c.HorVer1)
		parseVal(line, "GALVOTRAPEDISTOR0=", &c.TrapeDistor0)
		parseVal(line, "GALVOTRAPEDISTOR1=", &c.TrapeDistor1)
		parseVal(line, "REDLIGHTOFFSETX=", &c.RedOffsetX)
		parseVal(line, "REDLIGHTOFFSETY=", &c.RedOffsetY)
		parseVal(line, "REDLIGHTSCALE=", &c.RedScaleX)
		parseVal(line, "REDLIGHTSCALEY=", &c.RedScaleY)
	}
	status.CfgLoaded = sc.Err() == nil
	applyCalibEnv(c) // markcfg7 的 REDLIGHT* 每次重讀都會被覆寫回檔案值 → env 覆寫一律在最後套用
	fillCalibStatus(*c, status)
}

// fillCalibStatus 把實際使用中的比例 / DAC-per-mm 放進狀態 (WebUI 診斷用)
func fillCalibStatus(c GalvoCalib, status *BoardStatus) {
	status.CalibScaleX = c.effectiveScale()
	status.CalibScaleY = c.effectiveScale()
	status.DacPerMMX, status.DacPerMMY = c.DACPerMM(false)
	status.RedDacPerMMX, status.RedDacPerMMY = c.DACPerMM(true)
	status.MirrorX, status.MirrorY = c.axisNegate()
	status.FieldSizeMM = calibSummary(c)
	status.DistorActive = c.distorActive()
	status.DistorKxRad, status.DistorKxCross, status.DistorKyRad, status.DistorKyCross = c.DistKxRad, c.DistKxCross, c.DistKyRad, c.DistKyCross
	status.RedOffsetXMM, status.RedOffsetYMM, status.RedScaleX, status.RedScaleY = c.RedOffsetX, c.RedOffsetY, c.RedScaleX, c.RedScaleY
	status.CalibEnv = append([]string(nil), c.EnvOverrides...)
}

// ---------------------------------------------------------------------------
// 直接指令路徑規劃 (純函式，不碰 USB；單元測試可直接驗證)
// ---------------------------------------------------------------------------

const (
	gotoStepDAC      = 512.0 // GotoXY 振鏡移動每步最大 DAC 距離 (避免機械衝擊)
	gotoMaxSteps     = 256   //
	gotoTargetDwell  = 4     // GotoXY 終點停留次數
	jumpStepDAC      = 512.0 // 雕刻 jump (雷射關) 每步最大 DAC 距離
	jumpMaxSteps     = 512   //
	jumpDwell        = 3     // 短 jump (≤ jumpHoldMinDAC) 終點停留次數
	jumpHoldMinDAC   = 500.0 // jump 距離超過此值 → 終點以時間煞車停留
	jumpHoldDwell    = 2500 * time.Microsecond
	jumpHoldRepeats  = 12   // 煞車停留最少 opGotoXY 次數
	laserOnDwell     = 4    // LaserSignalOn 之後在起點重複 opGotoXY 次數 (光纖脈衝能量建立)
	laserOffDwell    = 3    // LaserSignalOff 之前在終點重複 opGotoXY 次數
	markDwell        = 2    // mark 頂點停留次數
	markMaxStepDAC   = 64.0 // mark 每步最大 DAC 距離 (≈ 0.12 mm；20 mm QR 模組 ≈ 340 DAC → 5~6 點)
	markMaxSteps     = 8192 // 單一 mark 線段最多步數
	cornerMinRepeats = 12   // 紅光預覽轉角最少重複 opGotoXY 次數 (另需滿足 previewCornerDwell 10 ms)
	moWarmup         = 8 * time.Millisecond
)

// stepsFor 依距離與每步最大 DAC 距離計算插值步數 (1..maxSteps)
func stepsFor(x0, y0, x1, y1 uint16, stepDAC float64, maxSteps int) int {
	d := math.Hypot(float64(x1)-float64(x0), float64(y1)-float64(y0))
	n := int(math.Ceil(d / stepDAC))
	if n < 1 {
		n = 1
	}
	if n > maxSteps {
		n = maxSteps
	}
	return n
}

// pathBuilder 產生 GotoXY 點序列；lineTo 以線性插值走到終點 (含終點)，並在終點重複 dwell 次 (總次數)
type pathBuilder struct {
	pts  [][2]uint16
	x, y uint16
}

func newPath(x, y uint16) *pathBuilder { return &pathBuilder{x: x, y: y} }

func (b *pathBuilder) lineTo(x, y uint16, steps, dwell int) {
	if steps < 1 {
		steps = 1
	}
	x0, y0 := float64(b.x), float64(b.y)
	for i := 1; i <= steps; i++ {
		t := float64(i) / float64(steps)
		b.pts = append(b.pts, [2]uint16{
			uint16(math.Round(x0 + t*(float64(x)-x0))),
			uint16(math.Round(y0 + t*(float64(y)-y0))),
		})
	}
	for i := 1; i < dwell; i++ {
		b.pts = append(b.pts, [2]uint16{x, y})
	}
	b.x, b.y = x, y
}

// gotoPath 從目前位置平滑移動到目標 (micro-step + 終點 4 次停留)
func gotoPath(fromX, fromY, toX, toY uint16) [][2]uint16 {
	b := newPath(fromX, fromY)
	b.lineTo(toX, toY, stepsFor(fromX, fromY, toX, toY, gotoStepDAC, gotoMaxSteps), gotoTargetDwell)
	return b.pts
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

// 紅光預覽速度上限 (主機端逐點 opGotoXY，控制卡無清單 FIFO 可用 → 每個指令就是一個位置設定點)：
// 舊版每邊固定 clamp(round(邊長 × 0.7), 24, 48) 步雙餘弦 → 110 mm 邊平均 2.29 mm / 指令、中段峰值 × 2.47 = 5.65 mm
// (≈ 2950 DAC) / 指令；USB 2.0 HS (480 Mbps) 直接指令往返約 0.1~0.25 ms → 指令速度 > 20,000 mm/s，遠超振鏡能力，
// 振鏡跟不上 (X / Y 鏡片慣量不同、落後量不同) → 大框邊線變形、轉角過衝勾角。雕刻 mark ≤ 64 DAC、jump ≤ 512 DAC / 指令。
// 新版：每指令 ≤ previewMaxStepMM (≈ jump 的 512 DAC)，起步 / 煞車各 previewRampSteps 步升餘弦加減速，轉角仍 10 ms 煞車。
const (
	previewMaxStepMM    = 1.0  // 每個 opGotoXY 最大步距 (邏輯 mm，≈ 521 DAC ≈ 雕刻 jump 的 512 DAC 上限)
	previewRampSteps    = 12   // 起步 / 煞車升餘弦加減速步數 (各約 6 mm)
	previewMaxEdgeSteps = 4096 // 單邊步數上限
	previewMinCircle    = 72   // 圓 / 橢圓最少點數
)

// previewCornerDwell 轉角 / 十字端點煞車停留時間：固定 10 ms (實機驗證)
func previewCornerDwell(sizeMM float64) time.Duration {
	return 10 * time.Millisecond
}

// previewProfile 長 lengthMM 的直線邊 → 每步累積比例 t_k (k = 1..N，t_N = 1 精確)。
// 速度權重：前 R 步升餘弦加速、定速、後 R 步升餘弦減速 (R = min(previewRampSteps, N/2))，
// 正規化後每步 ≤ previewMaxStepMM；起點 / 終點附近步距趨近 0 (轉角前完全煞車)。
func previewProfile(lengthMM float64) []float64 {
	if !(lengthMM > 0) {
		return []float64{1}
	}
	weights := func(n int) ([]float64, float64, float64) {
		r := min(previewRampSteps, n/2)
		w := make([]float64, n)
		sum, peak := 0.0, 0.0
		for k := range w {
			v := 1.0
			if r > 0 {
				if e := math.Min((float64(k)+0.5)/float64(r), (float64(n-k)-0.5)/float64(r)); e < 1 {
					v = (1 - math.Cos(math.Pi*e)) / 2
				}
			}
			w[k] = v
			sum += v
			peak = math.Max(peak, v)
		}
		return w, sum, peak
	}
	n := clampInt(int(math.Ceil(lengthMM/previewMaxStepMM))+previewRampSteps, 1, previewMaxEdgeSteps)
	w, sum, peak := weights(n)
	for n < previewMaxEdgeSteps && lengthMM*peak/sum > previewMaxStepMM {
		n++
		w, sum, peak = weights(n)
	}
	t := make([]float64, n)
	acc := 0.0
	for k, v := range w {
		acc += v
		t[k] = acc / sum
	}
	t[n-1] = 1
	return t
}

// previewPt 紅光預覽點；dwell > 0 表示轉角：在此點持續送 opGotoXY 直到經過 dwell 且至少 cornerMinRepeats 次
type previewPt struct {
	x, y  uint16
	dwell time.Duration
}

// sCurveBuilder 紅光預覽直線邊：在邏輯 mm 空間依 previewProfile 插值 (每步 ≤ 1 mm、兩端升餘弦加減速)，
// 每個點都經 at (= mmToGalvoDAC 紅光，含 2D 失真 prewarp) → 外框直邊在實體上是直線 (與雕刻相同的補償)；
// 轉角 / 端點座標與 at(轉角) 完全相同。
type sCurveBuilder struct {
	pts  []previewPt
	x, y float64 // 目前位置 (邏輯 mm)
	at   func(x, y float64) (uint16, uint16)
}

func (b *sCurveBuilder) start(x, y float64, dwell time.Duration) {
	dx, dy := b.at(x, y)
	b.pts = append(b.pts, previewPt{dx, dy, dwell})
	b.x, b.y = x, y
}

func (b *sCurveBuilder) edge(x, y float64, dwell time.Duration) {
	x0, y0 := b.x, b.y
	prof := previewProfile(math.Hypot(x-x0, y-y0))
	for k, t := range prof {
		px, py := x0+t*(x-x0), y0+t*(y-y0)
		var dw time.Duration
		if k == len(prof)-1 {
			px, py, dw = x, y, dwell
		}
		dx, dy := b.at(px, py)
		b.pts = append(b.pts, previewPt{dx, dy, dw})
	}
	b.x, b.y = x, y
}

// ellipsePerimeter Ramanujan 近似周長 (半軸 a, b)
func ellipsePerimeter(a, b float64) float64 {
	return math.Pi * (3*(a+b) - math.Sqrt((3*a+b)*(a+3*b)))
}

// previewLoop 置中正方形 / 圓 / 十字 (舊介面)：= previewLoopRect(寬 = 高 = sizeMM、偏移 0)
func previewLoop(c GalvoCalib, shape string, sizeMM float64) []previewPt {
	return previewLoopRect(c, PreviewRequest{Shape: shape, WidthMM: sizeMM, HeightMM: sizeMM})
}

// previewLoopRect 紅光預覽一圈的點序列 (從 loop[0] 開始、回到 loop[0] 前結束，可無縫重複)。
// 外框 = WidthMM × HeightMM、中心 (OffsetXMM, OffsetYMM)；p 應已 normalized()。
// 方框四角 (左上 → 右上 → 右下 → 左下)：每邊 previewProfile (每步 ≤ 1 mm、兩端加減速)，轉角 10 ms 時間煞車
// → 任何尺寸 / 長寬比都是銳利 90° 轉角。圓 → 橢圓 (半軸 = 寬 / 2、高 / 2，等角速度、每步 ≤ 1 mm)；
// 十字 → 水平長 = 寬、垂直長 = 高。
func previewLoopRect(c GalvoCalib, p PreviewRequest) []previewPt {
	hx, hy := p.WidthMM/2.0, p.HeightMM/2.0
	ox, oy := p.OffsetXMM, p.OffsetYMM
	at := func(x, y float64) (uint16, uint16) { return c.mmToGalvoDAC(ox+x, oy+y, true) }
	dwell := previewCornerDwell(math.Max(p.WidthMM, p.HeightMM))
	switch p.Shape {
	case "circle": // 圓沒有轉角：等角速度，點數 ≥ 72 且每步 ≤ previewMaxStepMM
		cnt := clampInt(int(math.Ceil(ellipsePerimeter(hx, hy)/previewMaxStepMM)), previewMinCircle, previewMaxEdgeSteps)
		pts := make([]previewPt, 0, cnt)
		for i := 0; i < cnt; i++ {
			ang := float64(i) / float64(cnt) * 2.0 * math.Pi
			x, y := at(hx*math.Cos(ang), hy*math.Sin(ang))
			pts = append(pts, previewPt{x: x, y: y})
		}
		return pts
	case "cross":
		b := &sCurveBuilder{at: at}
		b.start(-hx, 0, dwell)
		b.edge(hx, 0, dwell) // 水平線：左 → 右
		b.edge(0, 0, 0)
		b.edge(0, hy, dwell) // 垂直線：上 → 下
		b.edge(0, -hy, dwell)
		b.edge(0, 0, 0)
		b.edge(-hx, 0, 0) // 回起點 (下一圈開頭停留)
		return b.pts[:len(b.pts)-1]
	default: // square / 矩形
		b := &sCurveBuilder{at: at}
		b.start(-hx, hy, dwell)
		b.edge(hx, hy, dwell)
		b.edge(hx, -hy, dwell)
		b.edge(-hx, -hy, dwell)
		b.edge(-hx, hy, 0) // 終點即下一圈起點 (下一圈開頭的停留)
		return b.pts[:len(b.pts)-1]
	}
}

// markStepDAC 雕刻 mark 每步 DAC 距離：speedWord 50..800 線性對應 8..64 DAC (× 0.08)，
// 250 → 20、380 → 30.4、450 → 36、>= 800 → 64 (上限 ≈ 0.12 mm，保留模組邊緣解析度)；
// 速度以步點密度調變，小模組 QR 不會被一步跨過
const (
	markStepPerSpeed = 0.08
	markMinStepDAC   = 8.0
)

func markStepDAC(speedWord uint16) float64 {
	return math.Max(markMinStepDAC, math.Min(markMaxStepDAC, float64(speedWord)*markStepPerSpeed))
}

func gotoOp(x, y uint16) []uint16 { return []uint16{opGotoXY, x, y} }

func holdOp(x, y uint16, dwell time.Duration, minRepeats int) []uint16 {
	return []uint16{opHostHold, x, y, uint16(dwell / time.Microsecond), uint16(minRepeats)}
}

// markProgram 把雕刻項目轉成 12-byte 直接指令序列 (不含開頭設定 / 結尾收尾)，起點為中心 (0x8000, 0x8000)：
//   - jump：雷射關 → 每步 ≤ 512 DAC 插值 GotoXY；距離 > 500 DAC 時在終點以 opHostHold 停留 2.5 ms (≥ 12 次)，
//     否則停留 3 次 → 振鏡完全靜止後才開光 (避免左緣 finder pattern 被削掉 / 變形)
//   - mark：LaserSignalOn → 起點重複 4 次 (光纖建立脈衝能量) → 每步 ≤ 64 DAC 插值 GotoXY、頂點停留 2 次
//   - 由 mark 轉 jump 或路徑結束：終點重複 3 次 → LaserSignalOff
func markProgram(items []lmcItem, speedWord uint16) [][]uint16 {
	prog := [][]uint16{{opLaserSignalOff}}
	laserOn := false
	curX, curY := uint16(lmcCenter), uint16(lmcCenter)
	mStep := markStepDAC(speedWord)
	laserOff := func() {
		for i := 0; i < laserOffDwell; i++ {
			prog = append(prog, gotoOp(curX, curY))
		}
		prog = append(prog, []uint16{opLaserSignalOff})
		laserOn = false
	}
	jumpTo := func(x, y uint16, brake bool) {
		dist := math.Hypot(float64(x)-float64(curX), float64(y)-float64(curY))
		hold := brake && dist > jumpHoldMinDAC
		b := newPath(curX, curY)
		dwell := jumpDwell
		if hold {
			dwell = 1
		}
		b.lineTo(x, y, stepsFor(curX, curY, x, y, jumpStepDAC, jumpMaxSteps), dwell)
		for _, p := range b.pts {
			prog = append(prog, gotoOp(p[0], p[1]))
		}
		if hold {
			prog = append(prog, holdOp(x, y, jumpHoldDwell, jumpHoldRepeats))
		}
		curX, curY = x, y
	}
	for _, it := range items {
		if it.mark {
			if !laserOn {
				prog = append(prog, []uint16{opLaserSignalOn})
				laserOn = true
				for i := 0; i < laserOnDwell; i++ {
					prog = append(prog, gotoOp(curX, curY))
				}
			}
			b := newPath(curX, curY)
			dwell := markDwell
			if it.pass {
				dwell = 1 // 細分中間點：不是頂點，不停留 (避免沿線出現加深的點)
			}
			b.lineTo(it.x, it.y, stepsFor(curX, curY, it.x, it.y, mStep, markMaxSteps), dwell)
			for _, p := range b.pts {
				prog = append(prog, gotoOp(p[0], p[1]))
			}
			curX, curY = it.x, it.y
		} else {
			if laserOn {
				laserOff()
			}
			jumpTo(it.x, it.y, true)
		}
	}
	if laserOn {
		laserOff()
	}
	jumpTo(lmcCenter, lmcCenter, false) // 雷射已關、之後不再開光：平滑回中心，不需煞車停留
	return prog
}

// execHold 執行 opHostHold：持續送 opGotoXY 直到經過 dwell 且至少 minRepeats 次
func execHold(h lmcCmdr, x, y uint16, dwell time.Duration, minRepeats int) error {
	t0 := time.Now()
	for n := 0; n < minRepeats || time.Since(t0) < dwell; n++ {
		if _, err := h.cmd(opGotoXY, x, y); err != nil {
			return err
		}
	}
	return nil
}

type shapeMarkParams struct {
	items     []lmcItem
	powerWord uint16
	speedWord uint16
}

// shapeMarkItems 與 driver_windows.go ExecuteLaserMark 相同的幾何 (圓 / 十字 / 方框) 與參數夾限
func shapeMarkItems(c GalvoCalib, req MarkRequest) shapeMarkParams {
	if req.SizeMM < 1 {
		req.SizeMM = 10
	}
	if req.SizeMM > markFieldMaxMM {
		req.SizeMM = markFieldMaxMM
	}
	if req.ScaleX < 0.7 || req.ScaleX > 1.3 {
		req.ScaleX = 1.0
	}
	if req.ScaleY < 0.7 || req.ScaleY > 1.3 {
		req.ScaleY = 1.0
	}
	if req.PowerPct < 1 {
		req.PowerPct = 20
	}
	if req.PowerPct > 100 {
		req.PowerPct = 100
	}
	if req.SpeedWord < 50 || req.SpeedWord > 5000 {
		req.SpeedWord = 348
	}
	powerWord := uint16(math.Round((req.PowerPct / 100.0) * 4095.0))
	radiusX := (req.SizeMM / 2.0) * req.ScaleX
	radiusY := (req.SizeMM / 2.0) * req.ScaleY

	b := &itemBuilder{c: c}
	switch req.Shape {
	case "circle":
		segs, overburn := 144, 3
		b.jump(radiusX, 0)
		for i := 1; i <= segs+overburn; i++ {
			ang := (float64(i) / float64(segs)) * 2.0 * math.Pi
			b.markTo(radiusX*math.Cos(ang), radiusY*math.Sin(ang), contourSubdivMM)
		}
	case "cross":
		b.jump(-radiusX, 0)
		b.markTo(radiusX, 0, contourSubdivMM)
		b.jump(0, -radiusY)
		b.markTo(0, radiusY, contourSubdivMM)
	default:
		b.jump(-radiusX, radiusY)
		b.markTo(radiusX, radiusY, contourSubdivMM)
		b.markTo(radiusX, -radiusY, contourSubdivMM)
		b.markTo(-radiusX, -radiusY, contourSubdivMM)
		b.markTo(-radiusX, radiusY, contourSubdivMM)
	}
	return shapeMarkParams{items: b.items, powerWord: powerWord, speedWord: req.SpeedWord}
}

type lmcItem struct {
	mark bool
	pass bool // 細分中間點 (markProgram 不做頂點停留)
	x, y uint16
	poly uint16
	// 邏輯 mm 座標 (itemBuilder 產生的項目才有；checkInField 依此檢查場範圍)
	lx, ly  float64
	logical bool
}

// itemBuilder 邏輯 mm → 雕刻項目。失真補償啟用時，mark 線段先在 mm 空間細分 (subdivideSegment) 再逐點 mmToGalvoDAC，
// 讓 pre-warp 也作用在線段中段；補償關閉時直線在 DAC 空間仍是直線 → 不細分 (指令數與舊版相同)。
type itemBuilder struct {
	c      GalvoCalib
	items  []lmcItem
	lx, ly float64
}

func (b *itemBuilder) add(mark, pass bool, x, y float64) {
	dx, dy := b.c.mmToGalvoDAC(x, y, false)
	b.items = append(b.items, lmcItem{mark: mark, pass: pass, x: dx, y: dy, lx: x, ly: y, logical: true})
	b.lx, b.ly = x, y
}

func (b *itemBuilder) jump(x, y float64) { b.add(false, false, x, y) }

// markTo 從目前位置雕到 (x, y)：中間細分點標記 pass，終點是頂點
func (b *itemBuilder) markTo(x, y, maxStepMM float64) {
	if b.c.distorActive() {
		pts := subdivideSegment(b.lx, b.ly, x, y, maxStepMM)
		for _, p := range pts[:len(pts)-1] {
			b.add(true, true, p[0], p[1])
		}
	}
	b.add(true, false, x, y)
}

func clampPowerSpeed(powerPct float64, speedWord uint16) (uint16, uint16) {
	if powerPct < 1 {
		powerPct = 35
	}
	if powerPct > 100 {
		powerPct = 100
	}
	if speedWord < 50 || speedWord > 5000 {
		speedWord = 450
	}
	return uint16(math.Round((powerPct / 100.0) * 4095.0)), speedWord
}

// qrMarkItems 與 driver_windows.go ExecuteQRCodeMark 相同：外框 + 合併閉合輪廓 + (選用) X + Y 交叉弓字形 hatch
func qrMarkItems(c GalvoCalib, req QRVectorRequest, vec QRVectorResponse) []lmcItem {
	scaleX, scaleY := clampScale(req.ScaleX), clampScale(req.ScaleY)
	half := vec.OverallMM / 2.0
	lg := func(px, py float64) (float64, float64) { return (px - half) * scaleX, (half - py) * scaleY }
	b := &itemBuilder{c: c}
	// 外框：先刻 OverallMM × OverallMM (= size_mm) 1:1 邊界框 (quiet zone 在框內)，同時預熱雷射再進入左上 finder pattern
	if !req.NoBorder && vec.OverallMM > 0 {
		b.jump(lg(0, 0))
		for _, p := range [][2]float64{{vec.OverallMM, 0}, {vec.OverallMM, vec.OverallMM}, {0, vec.OverallMM}, {0, 0}} {
			x, y := lg(p[0], p[1])
			b.markTo(x, y, contourSubdivMM)
		}
	}
	for _, poly := range vec.ContoursMM {
		if len(poly) < 3 {
			continue
		}
		x0, y0 := lg(poly[0][0], poly[0][1])
		b.jump(x0, y0)
		for i := 1; i < len(poly); i++ {
			x, y := lg(poly[i][0], poly[i][1])
			b.markTo(x, y, contourSubdivMM)
		}
		b.markTo(x0, y0, contourSubdivMM)
	}

	// 填充：GenerateQRVector 已產生 X + Y 交叉 (或僅 X) 弓字形線段；每段 = jump 到起點 + mark 到終點
	for _, seg := range vec.HatchMM {
		b.jump(lg(seg[0][0], seg[0][1]))
		x, y := lg(seg[1][0], seg[1][1])
		b.markTo(x, y, hatchSubdivMM)
	}
	return b.items
}

// vectorMarkItems 與 driver_windows.go ExecuteVectorMark 相同：輪廓 + vectorHatchSegments 填充
func vectorMarkItems(c GalvoCalib, req VectorMarkRequest) ([]lmcItem, error) {
	if len(req.Polylines) == 0 {
		return nil, fmt.Errorf("沒有可雕刻的 SVG 向量路徑")
	}
	if req.WidthMM <= 0 || req.HeightMM <= 0 || req.WidthMM > markFieldMaxMM || req.HeightMM > markFieldMaxMM {
		return nil, fmt.Errorf("SVG 實體尺寸超出工作區範圍 (1~%g mm)", markFieldMaxMM)
	}
	lg := vectorLogical(req)
	b := &itemBuilder{c: c}
	for _, pl := range req.Polylines {
		if len(pl.Points) < 2 {
			continue
		}
		x0, y0 := lg(pl.Points[0][0], pl.Points[0][1])
		b.jump(x0, y0)
		for i := 1; i < len(pl.Points); i++ {
			x, y := lg(pl.Points[i][0], pl.Points[i][1])
			b.markTo(x, y, contourSubdivMM)
		}
		if pl.Closed {
			b.markTo(x0, y0, contourSubdivMM)
		}
	}

	// 填充：vector_hatch.go 共用的 Even-Odd 掃描線（水平；CrossHatch 時再加垂直），弓字形往返
	for _, h := range vectorHatchSegments(req) {
		b.jump(lg(h.x1, h.y1))
		x, y := lg(h.x2, h.y2)
		b.markTo(x, y, hatchSubdivMM)
	}
	if len(b.items) == 0 {
		return nil, fmt.Errorf("產生的雕刻指令為空")
	}
	return b.items, nil
}

// ---------------------------------------------------------------------------
// usbfs 傳輸層
// ---------------------------------------------------------------------------

type usbdevfsBulkTransfer struct {
	ep      uint32
	length  uint32
	timeout uint32 // ms
	data    unsafe.Pointer
}

func usbIoc(dir, nr, size uintptr) uintptr { return dir<<30 | size<<16 | uintptr('U')<<8 | nr }

var (
	usbdevfsBulk             = usbIoc(3, 2, unsafe.Sizeof(usbdevfsBulkTransfer{})) // _IOWR('U', 2, ...)
	usbdevfsClaimInterface   = usbIoc(2, 15, 4)                                    // _IOR('U', 15, unsigned int)
	usbdevfsReleaseInterface = usbIoc(2, 16, 4)                                    // _IOR('U', 16, unsigned int)
)

func usbIoctl(fd int, req uintptr, arg unsafe.Pointer) (int, error) {
	r, _, e := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(arg))
	if e != 0 {
		return int(r), e
	}
	return int(r), nil
}

// usbRoot 可在測試中覆寫
var usbRoot = "/dev/bus/usb"

// isLMCDescriptor 判斷 usbfs 節點開頭的 USB device descriptor 是否為 9588:9899
func isLMCDescriptor(desc []byte) bool {
	return len(desc) >= 12 && desc[1] == 0x01 &&
		binary.LittleEndian.Uint16(desc[8:]) == lmcVID &&
		binary.LittleEndian.Uint16(desc[10:]) == lmcPID
}

// findLMCPath 掃描 /dev/bus/usb/*/* (讀 device descriptor，不需 sysfs)；每次操作重新尋找以支援重新插拔
func findLMCPath() (string, error) {
	nodes, _ := filepath.Glob(filepath.Join(usbRoot, "*", "*"))
	for _, p := range nodes {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		desc := make([]byte, 18)
		n, _ := io.ReadFull(f, desc)
		f.Close()
		if isLMCDescriptor(desc[:n]) {
			return p, nil
		}
	}
	return "", errLMCNotFound
}

type lmcHandle struct {
	fd   int
	path string
}

func openLMC() (*lmcHandle, error) {
	path, err := findLMCPath()
	if err != nil {
		return nil, err
	}
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("無法開啟 %s (權限不足或未 passthrough)：%w", path, err)
	}
	iface := uint32(lmcInterface)
	deadline := time.Now().Add(lmcClaimWait)
	for {
		_, err = usbIoctl(fd, usbdevfsClaimInterface, unsafe.Pointer(&iface))
		if err == nil {
			return &lmcHandle{fd: fd, path: path}, nil
		}
		if !errors.Is(err, syscall.EBUSY) || time.Now().After(deadline) {
			syscall.Close(fd)
			if errors.Is(err, syscall.EBUSY) {
				return nil, fmt.Errorf("控制卡 %s 正由另一個服務使用中 (EBUSY)，請稍後再試", path)
			}
			return nil, fmt.Errorf("claim interface 失敗 (%s)：%w", path, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (h *lmcHandle) close() {
	iface := uint32(lmcInterface)
	_, _ = usbIoctl(h.fd, usbdevfsReleaseInterface, unsafe.Pointer(&iface))
	syscall.Close(h.fd)
}

func (h *lmcHandle) bulk(ep uint32, buf []byte, timeoutMs uint32) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	xfer := usbdevfsBulkTransfer{ep: ep, length: uint32(len(buf)), timeout: timeoutMs, data: unsafe.Pointer(&buf[0])}
	n, err := usbIoctl(h.fd, usbdevfsBulk, unsafe.Pointer(&xfer))
	runtime.KeepAlive(buf)
	return n, err
}

func encodeLMCCmd(op uint16, p ...uint16) []byte {
	pkt := make([]byte, 12)
	binary.LittleEndian.PutUint16(pkt[0:], op)
	for i := 0; i < len(p) && i < 5; i++ {
		binary.LittleEndian.PutUint16(pkt[2+2*i:], p[i])
	}
	return pkt
}

func decodeLMCResult(b []byte) tagResult {
	var w [8]uint16
	for i := 0; i < 8 && 2*i+1 < len(b); i++ {
		w[i] = binary.LittleEndian.Uint16(b[2*i:])
	}
	return tagResult{w[0], w[1], w[2], w[3], w[4], w[5], w[6], w[7]}
}

// cmd 送出 12-byte 指令並讀回回應 (對應 LMCMIO.dll MIO_Cmd)
func (h *lmcHandle) cmd(op uint16, p ...uint16) (tagResult, error) {
	if op >= opHostHold {
		return tagResult{}, fmt.Errorf("0x%04X 是主機端虛擬指令，不可送到控制卡", op)
	}
	if op == opForbiddenExecList {
		return tagResult{}, fmt.Errorf("opExecuteList (0x0005) 已停用：會讓控制卡鎖死在 0x0226")
	}
	pkt := encodeLMCCmd(op, p...)
	if n, err := h.bulk(lmcEpOut, pkt, lmcCmdTimeoutMs); err != nil || n != len(pkt) {
		return tagResult{}, fmt.Errorf("cmd 0x%04X 寫入 EP 0x%02X 失敗 (n=%d)：%v", op, lmcEpOut, n, err)
	}
	in := make([]byte, 512)
	n, err := h.bulk(lmcEpIn, in, lmcCmdTimeoutMs)
	if err != nil {
		return tagResult{}, fmt.Errorf("cmd 0x%04X 讀取 EP 0x%02X 失敗：%v", op, lmcEpIn, err)
	}
	return decodeLMCResult(in[:n]), nil
}

// lmcCmdr 抽象 12-byte 指令通道 (實機為 *lmcHandle；測試用錄製器)
type lmcCmdr interface {
	cmd(op uint16, p ...uint16) (tagResult, error)
}

// runCmds 依序送出指令，遇錯即停
func runCmds(h lmcCmdr, cmds ...[]uint16) error {
	for _, c := range cmds {
		if _, err := h.cmd(c[0], c[1:]...); err != nil {
			return err
		}
	}
	return nil
}

// ensureReady 初始化 / 復原：opReset(0x0003) + opResetList(0x0012)，把 0x0226 等錯誤狀態清回 0x0220
func ensureReady(h lmcCmdr) error {
	return runCmds(h, []uint16{opReset}, []uint16{opResetList})
}

// ---------------------------------------------------------------------------
// LaserController 實作
// ---------------------------------------------------------------------------

type UsbLmcDriver struct {
	mu             sync.Mutex
	ezcadDir       string
	allowEmission  bool
	outPort        uint16
	calib          GalvoCalib
	previewing     atomic.Bool
	stopFlag       atomic.Bool
	previewEndUnix atomic.Int64
	pendingLoop    atomic.Pointer[[]previewPt]    // 預覽中再按 F1 (外框改變) → 下一圈換成新外框
	lastPreview    atomic.Pointer[PreviewRequest] // 最後一次紅光外框 (normalized)，/api/status preview_frame
	lastX          atomic.Uint32
	lastY          atomic.Uint32
	cachedStatus   BoardStatus
	rawLogOnce     sync.Once
}

func newUsbLmcDriver(ezcadDir string) *UsbLmcDriver {
	d := &UsbLmcDriver{
		ezcadDir:      ezcadDir,
		allowEmission: os.Getenv(envAllowEmission) == "1",
		outPort:       outPortIdle,
		calib:         defaultGalvoCalib(),
	}
	d.calib.MirrorX, d.calib.MirrorY = envMirror()
	if d.calib.MirrorX || d.calib.MirrorY {
		log.Printf("[usblmc] 振鏡極性覆寫：%s=%v、%s=%v", envMirrorX, d.calib.MirrorX, envMirrorY, d.calib.MirrorY)
	}
	var st BoardStatus
	loadMarkCfg7(ezcadDir, &d.calib, &st)
	if len(d.calib.EnvOverrides) > 0 {
		log.Printf("[usblmc] 校正覆寫：%s", strings.Join(d.calib.EnvOverrides, "、"))
	}
	log.Printf("[usblmc] %s", calibSummary(d.calib))
	d.lastX.Store(lmcCenter)
	d.lastY.Store(lmcCenter)
	return d
}

// usbLMCAvailable 控制卡存在且本程序可讀寫開啟 (不 claim、不送任何指令)
func usbLMCAvailable() bool {
	path, err := findLMCPath()
	if err != nil {
		return false
	}
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	syscall.Close(fd)
	return true
}

func (d *UsbLmcDriver) platform() string {
	return fmt.Sprintf("%s (%s) [USBLMCV4 Hardware]", runtime.GOOS, runtime.GOARCH)
}

func (d *UsbLmcDriver) emissionGate() error {
	if d.allowEmission {
		return nil
	}
	return fmt.Errorf("Linux USB 實體出光安全鎖未開啟：確認雷射工作區安全後，於 compose 設定 %s=1 並重建 container", envAllowEmission)
}

func (d *UsbLmcDriver) setPos(x, y uint16) {
	d.lastX.Store(uint32(x))
	d.lastY.Store(uint32(y))
}

func (d *UsbLmcDriver) GetStatus() BoardStatus {
	if d.previewing.Load() {
		st := d.cachedStatus
		st.Platform = d.platform()
		st.Connected = true
		st.PreviewActive = true
		rem := int(d.previewEndUnix.Load() - time.Now().Unix())
		if rem < 0 {
			rem = 0
		}
		st.PreviewRemainSec = rem
		if p := d.lastPreview.Load(); p != nil {
			st.PreviewFrame = previewFrameText(true, *p)
		}
		st.GalvoX = uint16(d.lastX.Load())
		st.GalvoY = uint16(d.lastY.Load())
		st.OutputPortHex = fmt.Sprintf("0x%04X", outPortRedLight)
		st.OutputPortBin = fmt.Sprintf("%016b", outPortRedLight)
		return st
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	status := BoardStatus{Platform: d.platform()}
	loadMarkCfg7(d.ezcadDir, &d.calib, &status)

	h, err := openLMC()
	if err != nil {
		status.ErrorMsg = err.Error()
		return status
	}
	defer h.close()
	status.HandleHex = "usbfs:" + h.path

	rVer, err := h.cmd(opGetVersion, 1)
	if err != nil {
		status.ErrorMsg = err.Error()
		return status
	}
	status.Connected = true
	// 自我修復：狀態字不是 0x0220 (例如 0x0226) → opReset + opResetList，再重讀
	if rVer.v3 != lmcReadyState {
		prev := rVer.v3
		if err := ensureReady(h); err == nil {
			if r2, err := h.cmd(opGetVersion, 1); err == nil {
				rVer = r2
			}
		}
		log.Printf("[usblmc] 狀態字 0x%04X ≠ 0x%04X → opReset + opResetList → 0x%04X", prev, lmcReadyState, rVer.v3)
	}
	status.StateHex = fmt.Sprintf("0x%04X (USB status word)", rVer.v3)

	var errs []string
	read := func(op uint16, p ...uint16) (tagResult, bool) {
		r, err := h.cmd(op, p...)
		if err != nil {
			errs = append(errs, err.Error())
			return r, false
		}
		return r, true
	}
	status.FirmwareVer = fmt.Sprintf("0x%04X (Sub: 0x%04X)", rVer.v1, rVer.v2)
	rSN, _ := read(opGetSerialNo)
	status.SerialNo = fmt.Sprintf("%d-%d", rSN.v1, rSN.v2)
	if rChip, ok := read(opGetChipID); ok {
		status.ChipIDState = fmt.Sprintf("Ret=%d | State=0x%04X (%d)", rChip.v0, rChip.v1, rChip.v1)
	} else {
		status.ChipIDState = "N/A (read error)"
	}
	rList, _ := read(opGetListStatus)
	status.ListReady = rList.v0 == 1
	status.ListStateHex = fmt.Sprintf("0x%04X", rList.v0)
	rPos, _ := read(opGetPositionXY)
	status.GalvoX, status.GalvoY = rPos.v1, rPos.v2
	d.setPos(rPos.v1, rPos.v2)
	rPort, _ := read(opReadPort)
	ioVal := rPort.v1
	status.InputPortHex = fmt.Sprintf("0x%04X", ioVal)
	status.InputPortBin = fmt.Sprintf("%016b", ioVal)
	status.OutputPortHex = fmt.Sprintf("0x%04X", d.outPort)
	status.OutputPortBin = fmt.Sprintf("%016b", d.outPort)
	status.HeadUnlocked = (ioVal&(1<<0)) != 0 && (ioVal&(1<<2)) != 0
	status.ButtonPressed = (ioVal & (1 << 15)) == 0
	if len(errs) > 0 {
		status.ErrorMsg = strings.Join(errs, "; ")
	}

	d.rawLogOnce.Do(func() {
		log.Printf("[usblmc] %s raw words: GetVersion=[%s] GetSerialNo=[%s] GetListStatus=[%s] GetPositionXY=[%s] ReadPort=[%s]",
			h.path, rVer, rSN, rList, rPos, rPort)
	})
	d.cachedStatus = status
	return status
}

// withDevice 在 d.mu 內開啟控制卡、執行 fn、釋放
func (d *UsbLmcDriver) withDevice(fn func(h *lmcHandle) error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	h, err := openLMC()
	if err != nil {
		return err
	}
	defer h.close()
	return fn(h)
}

func (d *UsbLmcDriver) WriteOutputPort(mask uint16, val uint16) error {
	d.stopFlag.Store(true)
	return d.withDevice(func(h *lmcHandle) error {
		d.outPort = (d.outPort & ^mask) | (val & mask)
		_, err := h.cmd(opWritePort, d.outPort, 0)
		return err
	})
}

// moveAlong 逐點送 opGotoXY 並更新即時座標；stop 回傳 true 時提前結束 (回傳 false 表示被中止)
func (d *UsbLmcDriver) moveAlong(h lmcCmdr, pts [][2]uint16, stop func() bool) (bool, error) {
	for _, p := range pts {
		if stop != nil && stop() {
			return false, nil
		}
		if _, err := h.cmd(opGotoXY, p[0], p[1]); err != nil {
			return false, err
		}
		d.setPos(p[0], p[1])
	}
	return true, nil
}

func (d *UsbLmcDriver) currentPos(h lmcCmdr) (uint16, uint16) {
	if r, err := h.cmd(opGetPositionXY); err == nil && !(r.v1 == 0 && r.v2 == 0) {
		return r.v1, r.v2
	}
	return uint16(d.lastX.Load()), uint16(d.lastY.Load())
}

// gotoXYOn：GetPositionXY → opReset → opResetList → SetControlMode(1) → 插值 opGotoXY + 終點 4 次停留
func (d *UsbLmcDriver) gotoXYOn(h lmcCmdr, x, y uint16) error {
	curX, curY := d.currentPos(h)
	if err := ensureReady(h); err != nil {
		return err
	}
	if _, err := h.cmd(opSetControlMode, 1); err != nil {
		return err
	}
	_, err := d.moveAlong(h, gotoPath(curX, curY, x, y), nil)
	return err
}

func (d *UsbLmcDriver) GotoXY(x uint16, y uint16) error {
	d.stopFlag.Store(true)
	return d.withDevice(func(h *lmcHandle) error { return d.gotoXYOn(h, x, y) })
}

func (d *UsbLmcDriver) RedLightPreview(sizeMM float64, speedParam int) error {
	return d.StartShapePreview(squarePreview(sizeMM, 3))
}

func (d *UsbLmcDriver) StartContinuousPreview(sizeMM float64, speedParam int, timeoutSec int) error {
	return d.StartShapePreview(squarePreview(sizeMM, timeoutSec))
}

func (d *UsbLmcDriver) StopPreview() error {
	d.stopFlag.Store(true)
	return nil
}

// previewSetup：opReset → SetControlMode(1) → opResetList (紅光仍關；移到起點後才由 previewMoveTo 開紅光)
func previewSetup(h lmcCmdr) error {
	return runCmds(h, []uint16{opReset}, []uint16{opSetControlMode, 1}, []uint16{opResetList})
}

// previewMoveTo 紅光關 → 平滑移到 (x, y) → 煞車停留 (≥ 10 ms 且 ≥ cornerMinRepeats 次) → 紅光開 (WritePort 0x0110)。
// 從中心 / 舊外框移到起點的過程不畫出紅色斜線，開紅光時振鏡已在起點靜止。回傳 false = 中途被中止 (紅光未開)。
// swapping = 預覽中換外框 (紅光已開、目前位置 = 最後送出的點)；否則為預覽開始 (紅光未開、以 GetPositionXY 讀位置)。
func (d *UsbLmcDriver) previewMoveTo(h lmcCmdr, x, y uint16, swapping bool, stop func() bool) (bool, error) {
	curX, curY := uint16(d.lastX.Load()), uint16(d.lastY.Load())
	if swapping {
		if _, err := h.cmd(opWritePort, d.outPort, 0); err != nil {
			return false, err
		}
	} else {
		curX, curY = d.currentPos(h)
	}
	if ok, err := d.moveAlong(h, gotoPath(curX, curY, x, y), stop); err != nil || !ok {
		return false, err
	}
	if err := execHold(h, x, y, previewCornerDwell(0), cornerMinRepeats); err != nil {
		return false, err
	}
	if stop() {
		return false, nil
	}
	if _, err := h.cmd(opWritePort, outPortRedLight, 0); err != nil {
		return false, err
	}
	return true, nil
}

// previewFinish (best-effort)：opResetList → WritePort(d.outPort) 紅光關 → 平滑回中心 (0x8000, 0x8000)
// → SetControlMode(1) → SetStandby(2000, 20, 1) → WritePort(d.outPort)
func (d *UsbLmcDriver) previewFinish(h lmcCmdr) {
	_, _ = h.cmd(opResetList)
	_, _ = h.cmd(opWritePort, d.outPort, 0)
	curX, curY := uint16(d.lastX.Load()), uint16(d.lastY.Load())
	if ok, _ := d.moveAlong(h, gotoPath(curX, curY, lmcCenter, lmcCenter), nil); !ok {
		_, _ = h.cmd(opGotoXY, lmcCenter, lmcCenter)
	}
	_, _ = h.cmd(opSetControlMode, 1)
	_, _ = h.cmd(opSetStandby, 2000, 20, 1)
	_, _ = h.cmd(opWritePort, d.outPort, 0)
	d.setPos(lmcCenter, lmcCenter)
}

// runPreviewLoop 送一圈預覽點；轉角點以時間為準持續送 opGotoXY (≥ dwell 且 ≥ cornerMinRepeats 次) 讓振鏡煞停
func (d *UsbLmcDriver) runPreviewLoop(h lmcCmdr, loop []previewPt, stop func() bool) error {
	for _, p := range loop {
		if stop() {
			return nil
		}
		t0 := time.Now()
		if _, err := h.cmd(opGotoXY, p.x, p.y); err != nil {
			return err
		}
		d.setPos(p.x, p.y)
		if p.dwell <= 0 {
			continue
		}
		for n := 1; n < cornerMinRepeats || time.Since(t0) < p.dwell; n++ {
			if _, err := h.cmd(opGotoXY, p.x, p.y); err != nil {
				return err
			}
		}
	}
	return nil
}

// runPreview 紅光預覽主迴圈 (不開 MO、不送 EnableLaser / LaserSignalOn)
func (d *UsbLmcDriver) runPreview(h lmcCmdr, loop []previewPt) error {
	if err := previewSetup(h); err != nil {
		return err
	}
	stop := func() bool { return d.stopFlag.Load() || time.Now().Unix() >= d.previewEndUnix.Load() }
	if ok, err := d.previewMoveTo(h, loop[0].x, loop[0].y, false, stop); err != nil || !ok {
		return err
	}
	for !stop() {
		if nl := d.pendingLoop.Swap(nil); nl != nil && len(*nl) > 0 {
			loop = *nl // 換外框：紅光關 → 移到新起點 → 停穩 → 紅光開
			if ok, err := d.previewMoveTo(h, loop[0].x, loop[0].y, true, stop); err != nil || !ok {
				return err
			}
		}
		if err := d.runPreviewLoop(h, loop, stop); err != nil {
			return err
		}
	}
	return nil
}

// StartShapePreview 紅光連續預覽：主機端逐點 opGotoXY (square / circle / cross；寬 × 高 + 中心偏移)；
// 每個指令 ≤ 1 mm、直線邊兩端升餘弦加減速，轉角 / 端點以 10 ms 時間停留煞車；先移到起點停穩才開紅光。
// 預覽進行中再次呼叫：延長逾時，並於下一圈換成新外框 (不中斷紅光)。
func (d *UsbLmcDriver) StartShapePreview(req PreviewRequest) error {
	timeoutSec := req.TimeoutSec
	if timeoutSec <= 0 || timeoutSec > 120 {
		timeoutSec = 30
	}
	norm := req.normalized()
	loop := previewLoopRect(d.calib, norm) // StepDelayMs 不影響步數 (步數只依邊長 / previewMaxStepMM)
	d.lastPreview.Store(&norm)
	if d.previewing.Load() {
		d.pendingLoop.Store(&loop)
		d.previewEndUnix.Store(time.Now().Add(time.Duration(timeoutSec) * time.Second).Unix())
		return nil
	}

	d.pendingLoop.Store(nil)
	d.stopFlag.Store(false)
	d.previewing.Store(true)
	d.previewEndUnix.Store(time.Now().Add(time.Duration(timeoutSec) * time.Second).Unix())

	go func() {
		d.mu.Lock()
		defer func() {
			d.previewing.Store(false)
			d.mu.Unlock()
		}()
		h, err := openLMC()
		if err != nil {
			log.Printf("[usblmc] 紅光預覽無法開啟控制卡：%v", err)
			return
		}
		defer h.close()
		if err := d.runPreview(h, loop); err != nil {
			log.Printf("[usblmc] 紅光預覽中斷：%v", err)
		}
		d.previewFinish(h)
	}()
	return nil
}

// PWM 頻率：opSetPwmHalfPeriod(0x001e) 參數 = 半週期 tick 數，時脈 20,000 tick·kHz (40 MHz / 2)
//
//	halfPeriod = 20000 / freqKHz → 20 kHz = 1000 (實機驗證預設)；夾限 200..5000 = 100..4 kHz
const (
	pwmTicksKHz    = 20000.0
	pwmHalfDefault = 1000 // 20 kHz
	pwmHalfMin     = 200  // 100 kHz
	pwmHalfMax     = 5000 // 4 kHz
	pwmPulseWidth  = 200
)

// pwmHalfPeriod freq_khz → opSetPwmHalfPeriod 參數；未設定 (<= 0) = 1000 (20 kHz)
func pwmHalfPeriod(freqKHz float64) uint16 {
	if !(freqKHz > 0) {
		return pwmHalfDefault
	}
	return uint16(clampInt(int(math.Round(pwmTicksKHz/freqKHz)), pwmHalfMin, pwmHalfMax))
}

// markHalfPeriod freq_khz 優先；否則 freq_word 視為原始半週期 word (與 driver_windows.go 相同，預設 1000)
func markHalfPeriod(freqKHz float64, freqWord uint16) uint16 {
	if freqKHz > 0 {
		return pwmHalfPeriod(freqKHz)
	}
	if freqWord == 0 {
		return pwmHalfDefault
	}
	return uint16(clampInt(int(freqWord), pwmHalfMin, pwmHalfMax))
}

// markSetup：Reset → EnableLaser → SetControlMode(1) → ResetList → 功率 DAC → PWM 半週期 / 脈寬 → Out4 → MO 開
func markSetup(h lmcCmdr, powerWord, halfPeriod uint16) error {
	if err := runCmds(h,
		[]uint16{opReset}, []uint16{opEnableLaser}, []uint16{opSetControlMode, 1}, []uint16{opResetList},
		[]uint16{opWriteAnalogPort1, powerWord}, []uint16{opSetPwmHalfPeriod, halfPeriod}, []uint16{opSetPwmPulseWidth, pwmPulseWidth},
		[]uint16{opWritePort, outPortIdle, 0}, []uint16{opIPGOpenMO, 1},
	); err != nil {
		return err
	}
	time.Sleep(moWarmup)
	return nil
}

// finishMark 雕刻結束 / 中止收尾 (best-effort，一律執行到底)：
// LaserSignalOff → MO 關 → DisableLaser → 回中心 → SetStandby → WritePort(0x0010)
func (d *UsbLmcDriver) finishMark(h lmcCmdr) {
	_, _ = h.cmd(opLaserSignalOff)
	_, _ = h.cmd(opIPGOpenMO, 0)
	_, _ = h.cmd(opDisableLaser)
	_, _ = h.cmd(opGotoXY, lmcCenter, lmcCenter)
	_, _ = h.cmd(opSetStandby, 2000, 20, 1)
	_, _ = h.cmd(opWritePort, outPortIdle, 0)
	d.outPort = outPortIdle
	d.setPos(lmcCenter, lmcCenter)
}

// markOn 在已開啟的控制卡上執行：設定 → 直接指令雕刻程式 → 收尾
func (d *UsbLmcDriver) markOn(h lmcCmdr, powerWord, halfPeriod uint16, prog [][]uint16) error {
	err := func() error {
		if err := markSetup(h, powerWord, halfPeriod); err != nil {
			return err
		}
		for _, c := range prog {
			if c[0] == opHostHold {
				if err := execHold(h, c[1], c[2], time.Duration(c[3])*time.Microsecond, int(c[4])); err != nil {
					return err
				}
				continue
			}
			if _, err := h.cmd(c[0], c[1:]...); err != nil {
				return err
			}
			if c[0] == opGotoXY {
				d.setPos(c[1], c[2])
			}
		}
		return nil
	}()
	d.finishMark(h)
	if err != nil {
		return fmt.Errorf("雕刻中止 (已送出 LaserSignalOff / MO 關閉 / DisableLaser 序列)：%w", err)
	}
	return nil
}

// checkInField 雕刻點的邏輯座標必須在 ±halfField mm (= markcfg7 FIELDSIZE / 2) 內，且 pre-warp 後的 DAC 在 0..65535 內。
// 只檢查邏輯座標：110 mm 角落 pre-warp 後指令約 (53.29, 56.36) mm，DAC 仍在範圍內，不可因此拒絕。
// mmToGalvoDAC 會把超出 0..65535 的值靜默夾限 → 圖形邊緣被壓扁，因此超出即整筆拒絕 (未開光)。
func checkInField(c GalvoCalib, items []lmcItem) error {
	lim := c.halfField() + 1e-6
	bad := func() error {
		return fmt.Errorf("雕刻範圍超出 %g × %g mm 場範圍 (請縮小尺寸或把 scale_x / scale_y 調回 1.0)，未開光", c.FieldSizeMM, c.FieldSizeMM)
	}
	for _, it := range items {
		if !it.logical {
			continue
		}
		if math.Abs(it.lx) > lim || math.Abs(it.ly) > lim {
			return bad()
		}
		if rx, ry := c.galvoRawDAC(it.lx, it.ly, false); rx < 0 || rx > 65535 || ry < 0 || ry > 65535 {
			return bad()
		}
	}
	return nil
}

// runMark 以 12-byte 直接指令雕刻 (不使用清單封包 / ExecuteList)
func (d *UsbLmcDriver) runMark(items []lmcItem, powerWord, speedWord, halfPeriod uint16) error {
	if err := d.emissionGate(); err != nil {
		return err
	}
	if len(items) == 0 {
		return fmt.Errorf("產生的雕刻指令為空")
	}
	if err := checkInField(d.calib, items); err != nil {
		return err
	}
	prog := markProgram(items, speedWord)
	d.stopFlag.Store(true) // 停止進行中的紅光預覽
	return d.withDevice(func(h *lmcHandle) error { return d.markOn(h, powerWord, halfPeriod, prog) })
}

func (d *UsbLmcDriver) ExecuteLaserMark(req MarkRequest) error {
	if err := d.emissionGate(); err != nil {
		return err
	}
	p := shapeMarkItems(d.calib, req)
	return d.runMark(p.items, p.powerWord, p.speedWord, markHalfPeriod(req.FreqKHz, req.FreqWord))
}

// qrMarkMinQuiet 雕刻用 QR 最小 quiet zone (模組數)；0 = 產生器預設 4
const qrMarkMinQuiet = 2

func (d *UsbLmcDriver) ExecuteQRCodeMark(req QRVectorRequest) (QRVectorResponse, error) {
	if req.QuietZone > 0 && req.QuietZone < qrMarkMinQuiet {
		req.QuietZone = qrMarkMinQuiet
	}
	vec := GenerateQRVector(req)
	if !vec.OK {
		return vec, fmt.Errorf("%s", vec.Error)
	}
	if err := d.emissionGate(); err != nil {
		return vec, err
	}
	powerWord, speedWord := clampPowerSpeed(req.PowerPct, req.SpeedWord)
	return vec, d.runMark(qrMarkItems(d.calib, req, vec), powerWord, speedWord, pwmHalfPeriod(req.FreqKHz))
}

func (d *UsbLmcDriver) ExecuteVectorMark(req VectorMarkRequest) error {
	if err := d.emissionGate(); err != nil {
		return err
	}
	items, err := vectorMarkItems(d.calib, req)
	if err != nil {
		return err
	}
	powerWord, speedWord := clampPowerSpeed(req.PowerPct, req.SpeedWord)
	return d.runMark(items, powerWord, speedWord, pwmHalfPeriod(req.FreqKHz))
}
