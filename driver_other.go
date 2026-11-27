//go:build !windows

package main

import (
"fmt"
"log"
"os"
"runtime"
"strings"
"sync"
"time"
)

type SimulatedJczDriver struct {
mu         sync.Mutex
galvoX     uint16
galvoY     uint16
inPort     uint16
outPort    uint16
previewEnd int64
lastPreview PreviewRequest // 最後一次紅光外框 (normalized)，/api/status preview_frame
}

// NewLaserController 選擇驅動 (環境變數 LASER_DRIVER)：
//   - "sim"：一律模擬模式
//   - "usb"：一律使用 Linux usbfs 原生驅動 (控制卡不在時 GetStatus 回報 Connected=false)
//   - 其他 / 未設定 (auto)：偵測到 9588:9899 且可讀寫開啟時使用 usbfs 驅動，否則模擬模式
func NewLaserController(ezcadDir string) LaserController {
switch strings.ToLower(strings.TrimSpace(os.Getenv("LASER_DRIVER"))) {
case "sim", "simulation":
return newSimulatedDriver()
case "usb":
log.Printf("[laser] LASER_DRIVER=usb → Linux usbfs USBLMCV4 驅動")
return newUsbLmcDriver(ezcadDir)
}
if usbLMCAvailable() {
log.Printf("[laser] 偵測到 BJJCZ USBLMCV4 (9588:9899) → Linux usbfs 驅動")
return newUsbLmcDriver(ezcadDir)
}
log.Printf("[laser] 未偵測到可存取的 USBLMCV4 控制卡 → 模擬模式")
return newSimulatedDriver()
}

func newSimulatedDriver() *SimulatedJczDriver {
return &SimulatedJczDriver{
galvoX:  32768,
galvoY:  32768,
inPort:  0xC01F,
outPort: 0x0010,
}
}

func (d *SimulatedJczDriver) GetStatus() BoardStatus {
d.mu.Lock()
defer d.mu.Unlock()
rem := int(d.previewEnd - time.Now().Unix())
active := rem > 0
if !active {
rem = 0
}
return BoardStatus{
Platform:         fmt.Sprintf("%s (%s) [Simulation Mode]", runtime.GOOS, runtime.GOARCH),
Connected:        true,
HandleHex:        "0xSIM01",
StateHex:         "0x0000 / 0x0220 / 0xED90",
FirmwareVer:      "0x8423 (Sub: 0x0009)",
SerialNo:         "7-6",
ChipIDState:      "Ret=0 | State=0x0000",
ListReady:        true,
ListStateHex:     "0x0001",
GalvoX:           d.galvoX,
GalvoY:           d.galvoY,
InputPortHex:     fmt.Sprintf("0x%04X", d.inPort),
InputPortBin:     fmt.Sprintf("%016b", d.inPort),
OutputPortHex:    fmt.Sprintf("0x%04X", d.outPort),
OutputPortBin:    fmt.Sprintf("%016b", d.outPort),
FieldSizeMM:      "110 x 110 mm (Raycus Fiber 20-80kHz)",
TotalParts:       "34957",
TotalTimeSec:     "22009",
HeadUnlocked:     true,
ButtonPressed:    false,
PreviewActive:    active,
PreviewRemainSec: rem,
PreviewFrame:     previewFrameText(active, d.lastPreview),
}
}

func (d *SimulatedJczDriver) WriteOutputPort(mask uint16, val uint16) error {
d.mu.Lock()
defer d.mu.Unlock()
d.outPort = (d.outPort & ^mask) | (val & mask)
return nil
}

func (d *SimulatedJczDriver) GotoXY(x uint16, y uint16) error {
d.mu.Lock()
defer d.mu.Unlock()
d.galvoX = x
d.galvoY = y
return nil
}

func (d *SimulatedJczDriver) RedLightPreview(sizeMM float64, speedParam int) error {
return d.StartShapePreview(squarePreview(sizeMM, 3))
}

func (d *SimulatedJczDriver) StartContinuousPreview(sizeMM float64, speedParam int, timeoutSec int) error {
return d.StartShapePreview(squarePreview(sizeMM, timeoutSec))
}

func (d *SimulatedJczDriver) StartShapePreview(req PreviewRequest) error {
d.mu.Lock()
defer d.mu.Unlock()
timeoutSec := req.TimeoutSec
if timeoutSec <= 0 {
timeoutSec = 30
}
d.lastPreview = req.normalized()
d.previewEnd = time.Now().Add(time.Duration(timeoutSec) * time.Second).Unix()
return nil
}

func (d *SimulatedJczDriver) StopPreview() error {
d.mu.Lock()
defer d.mu.Unlock()
d.previewEnd = 0
return nil
}

func (d *SimulatedJczDriver) ExecuteLaserMark(req MarkRequest) error {
return nil
}

func (d *SimulatedJczDriver) ExecuteQRCodeMark(req QRVectorRequest) (QRVectorResponse, error) {
return GenerateQRVector(req), nil
}

func (d *SimulatedJczDriver) ExecuteVectorMark(req VectorMarkRequest) error {
return nil
}