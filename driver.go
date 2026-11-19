package main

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
CfgLoaded        bool    `json:"cfg_loaded"`
CalibScaleX      float64 `json:"calib_scale_x,omitempty"`
CalibScaleY      float64 `json:"calib_scale_y,omitempty"`
DacPerMMX        float64 `json:"dac_per_mm_x,omitempty"`
DacPerMMY        float64 `json:"dac_per_mm_y,omitempty"`
RedDacPerMMX     float64 `json:"red_dac_per_mm_x,omitempty"`
RedDacPerMMY     float64 `json:"red_dac_per_mm_y,omitempty"`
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

type LaserController interface {
GetStatus() BoardStatus
WriteOutputPort(mask uint16, val uint16) error
GotoXY(x uint16, y uint16) error
RedLightPreview(sizeMM float64, speedParam int) error
StartContinuousPreview(sizeMM float64, speedParam int, timeoutSec int) error
StartShapePreview(shape string, sizeMM float64, speedParam int, timeoutSec int) error
StopPreview() error
ExecuteLaserMark(req MarkRequest) error
ExecuteQRCodeMark(req QRVectorRequest) (QRVectorResponse, error)
ExecuteVectorMark(req VectorMarkRequest) error
}