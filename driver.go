package main

import (
"fmt"
"math"
"os"
)

type BoardStatus struct {
Platform         string `json:"platform"`
Connected        bool   `json:"connected"`
HandleHex        string `json:"handle_hex"`
StateHex         string `json:"state_hex"`
FirmwareVer      string `json:"firmware_ver"`
SerialNo         string `json:"serial_no"`
ChipIDState      string `json:"chip_id_state"`
ListReady        bool   `json:"list_ready"`
ListStateHex     string `json:"list_state_hex"`
GalvoX           uint16 `json:"galvo_x"`
GalvoY           uint16 `json:"galvo_y"`
InputPortHex     string `json:"input_port_hex"`
InputPortBin     string `json:"input_port_bin"`
OutputPortHex    string `json:"output_port_hex"`
OutputPortBin    string `json:"output_port_bin"`
FieldSizeMM      string `json:"field_size_mm"`
TotalParts       string `json:"total_parts"`
TotalTimeSec     string `json:"total_time_sec"`
HeadUnlocked     bool   `json:"head_unlocked"`
ButtonPressed    bool   `json:"button_pressed"`
PreviewActive    bool   `json:"preview_active"`
PreviewRemainSec int    `json:"preview_remain_sec"`
PreviewFrame     string `json:"preview_frame,omitempty"` // 進行中的紅光外框：「寬 × 高 mm @ 中心 (X, Y)」
CfgLoaded        bool    `json:"cfg_loaded"`
CalibScaleX      float64 `json:"calib_scale_x,omitempty"`
CalibScaleY      float64 `json:"calib_scale_y,omitempty"`
DacPerMMX        float64 `json:"dac_per_mm_x,omitempty"`
DacPerMMY        float64 `json:"dac_per_mm_y,omitempty"`
RedDacPerMMX     float64 `json:"red_dac_per_mm_x,omitempty"`
RedDacPerMMY     float64 `json:"red_dac_per_mm_y,omitempty"`
MirrorX          bool    `json:"mirror_x"` // 實際生效的 X 反向 (GALVONEGATE0 XOR LASER_MIRROR_X)
MirrorY          bool    `json:"mirror_y"` // 實際生效的 Y 反向 (GALVONEGATE1 XOR LASER_MIRROR_Y)
// 實測 2D 失真正向模型係數 (實體 = 指令 × (1 + K_rad·軸² + K_cross·另一軸²)，正值 = 實際比指令大；驅動以反函數補償)
DistorActive     bool     `json:"distor_active"`
DistorKxRad      float64  `json:"distor_kx_rad"`
DistorKxCross    float64  `json:"distor_kx_cross"`
DistorKyRad      float64  `json:"distor_ky_rad"`
DistorKyCross    float64  `json:"distor_ky_cross"`
RedOffsetXMM     float64  `json:"red_offset_x_mm"` // 紅光偏移 (硬體振鏡座標，不受 LASER_MIRROR_X/Y 翻轉)
RedOffsetYMM     float64  `json:"red_offset_y_mm"`
RedScaleX        float64  `json:"red_scale_x"`
RedScaleY        float64  `json:"red_scale_y"`
CalibEnv         []string `json:"calib_env,omitempty"` // 生效中 / 無效被忽略的 LASER_DISTOR_* / LASER_RED_* 覆寫
ErrorMsg         string `json:"error_msg,omitempty"`
}

type MarkRequest struct {
Shape     string  `json:"shape"`
SizeMM    float64 `json:"size_mm"`
ScaleX    float64 `json:"scale_x"`
ScaleY    float64 `json:"scale_y"`
PowerPct  float64 `json:"power_pct"`
SpeedWord uint16  `json:"speed_word"`
FreqWord  uint16  `json:"freq_word"`
FreqKHz   float64 `json:"freq_khz"` // > 0 時優先 (4..100 kHz → opSetPwmHalfPeriod = 20000 / kHz)
}

type VectorPolyline struct {
Points [][2]float64 `json:"points"` // 實體毫米座標 (已正規化至 0 ~ WidthMM, 0 ~ HeightMM)
Closed bool         `json:"closed"`
NoHatch bool        `json:"no_hatch,omitempty"` // true = 只刻輪廓：不參與 Even-Odd 填充（外框、細小文字），輪廓照刻
}

type VectorMarkRequest struct {
WidthMM     float64          `json:"width_mm"`
HeightMM    float64          `json:"height_mm"`
Polylines   []VectorPolyline `json:"polylines"`
HatchStepMM float64          `json:"hatch_step_mm"` // 0 = 僅外輪廓，>0 = 閉合路徑內部 Even-Odd 填充（vector_hatch.go）
CrossHatch  bool             `json:"cross_hatch"`   // true = 水平填充後再加一道垂直填充（X + Y 十字交叉）
OutlineOnly bool             `json:"outline_only"`  // true = 忽略 HatchStepMM，只刻輪廓
ScaleX      float64          `json:"scale_x"`
ScaleY      float64          `json:"scale_y"`
PowerPct    float64          `json:"power_pct"`
SpeedWord   uint16           `json:"speed_word"`
FreqKHz     float64          `json:"freq_khz"` // 0 = 20 kHz
}

// PreviewRequest F1 紅光預覽 (/api/redlight、/api/preview/start)。
// Shape / SizeMM / StepDelayMs / TimeoutSec 沿用舊 JSON 鍵 ("Shape"、"SizeMM"…，大小寫不拘)；
// 新增 width_mm / height_mm / offset_x_mm / offset_y_mm：雕刻圖元外接框 (mm) 與其中心相對場中心的偏移
// (X 右正、Y 上正，與 ExecuteVectorMark 的 (x − halfW, halfH − y) 同一座標系)。
type PreviewRequest struct {
Shape       string
SizeMM      float64
StepDelayMs int
TimeoutSec  int
WidthMM     float64 `json:"width_mm"`
HeightMM    float64 `json:"height_mm"`
OffsetXMM   float64 `json:"offset_x_mm"`
OffsetYMM   float64 `json:"offset_y_mm"`
}

const (
previewMinMM     = 1.0
// markFieldMaxMM 雕刻 / 紅光可用最大寬高 = markcfg7 FIELDSIZE (110 mm 場鏡全幅)；
// 雕刻 DAC 是否超出場範圍另由 UsbLmcDriver.checkInField 擋下 (避免 scale_x / scale_y > 1 時被靜默夾扁)
markFieldMaxMM   = 110.0
previewMaxMM     = markFieldMaxMM
previewDefaultMM = 15.0
)

// squarePreview 舊呼叫方式 (置中正方形) 的 PreviewRequest
func squarePreview(sizeMM float64, timeoutSec int) PreviewRequest {
return PreviewRequest{Shape: "square", SizeMM: sizeMM, TimeoutSec: timeoutSec}
}

// normalized 向下相容：WidthMM 或 HeightMM <= 0 → 兩者 = SizeMM (SizeMM <= 0 → 15)；
// 寬高夾限 1..110 mm；偏移夾限使整個外框留在 ±55 mm 場範圍內；SizeMM = max(寬, 高)。
func (p PreviewRequest) normalized() PreviewRequest {
if p.Shape == "" {
p.Shape = "square"
}
if !(p.SizeMM > 0) {
p.SizeMM = previewDefaultMM
}
if !(p.WidthMM > 0) || !(p.HeightMM > 0) {
p.WidthMM, p.HeightMM = p.SizeMM, p.SizeMM
}
clampF := func(v, lo, hi float64) float64 { return math.Max(lo, math.Min(hi, v)) }
p.WidthMM = clampF(p.WidthMM, previewMinMM, previewMaxMM)
p.HeightMM = clampF(p.HeightMM, previewMinMM, previewMaxMM)
if math.IsNaN(p.OffsetXMM) || math.IsInf(p.OffsetXMM, 0) {
p.OffsetXMM = 0
}
if math.IsNaN(p.OffsetYMM) || math.IsInf(p.OffsetYMM, 0) {
p.OffsetYMM = 0
}
lim := previewMaxMM / 2.0
p.OffsetXMM = clampF(p.OffsetXMM, -(lim - p.WidthMM/2.0), lim-p.WidthMM/2.0)
p.OffsetYMM = clampF(p.OffsetYMM, -(lim - p.HeightMM/2.0), lim-p.HeightMM/2.0)
p.SizeMM = math.Max(p.WidthMM, p.HeightMM)
return p
}

// previewFrameText /api/status 顯示用；未預覽 → ""
func previewFrameText(active bool, p PreviewRequest) string {
if !active || !(p.WidthMM > 0) {
return ""
}
return fmt.Sprintf("%s %.1f × %.1f mm @ 中心 (%+.1f, %+.1f) mm", p.Shape, p.WidthMM, p.HeightMM, p.OffsetXMM, p.OffsetYMM)
}

// 振鏡軸向極性覆寫 (compose environment)：LASER_MIRROR_X=1 左右翻轉、LASER_MIRROR_Y=1 上下翻轉；
// 與 markcfg7 GALVONEGATE0 / GALVONEGATE1 以 XOR 疊加，紅光預覽與所有雕刻共用同一個 mmToGalvoDAC。
const (
envMirrorX = "LASER_MIRROR_X"
envMirrorY = "LASER_MIRROR_Y"
)

func envMirror() (bool, bool) {
return os.Getenv(envMirrorX) == "1", os.Getenv(envMirrorY) == "1"
}

type LaserController interface {
GetStatus() BoardStatus
WriteOutputPort(mask uint16, val uint16) error
GotoXY(x uint16, y uint16) error
RedLightPreview(sizeMM float64, speedParam int) error
StartContinuousPreview(sizeMM float64, speedParam int, timeoutSec int) error
StartShapePreview(req PreviewRequest) error
StopPreview() error
ExecuteLaserMark(req MarkRequest) error
ExecuteQRCodeMark(req QRVectorRequest) (QRVectorResponse, error)
ExecuteVectorMark(req VectorMarkRequest) error
}