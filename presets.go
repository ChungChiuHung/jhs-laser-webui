package main

import (
	"fmt"
	"math"
	"strings"
)

// ===== 30W 光纖雷射 (110 × 110 mm 場鏡) 材質預設參數 =====

const presetLaserModel = "30W Fiber Laser (110 × 110 mm lens)"

// MaterialPreset 官方材質預設；size_mm 僅在項目尚未設定 (< 5 mm) 時帶入
type MaterialPreset struct {
	Key         string  `json:"key"`
	Label       string  `json:"label"`
	Summary     string  `json:"summary"`
	SizeMM      float64 `json:"size_mm"`
	PowerPct    float64 `json:"power_pct"`
	SpeedWord   uint16  `json:"speed_word"`
	FreqKHz     float64 `json:"freq_khz"`
	HatchStepMM float64 `json:"hatch_step_mm"`
	CrossHatch  bool    `json:"cross_hatch"`
	NoBorder    bool    `json:"no_border"`
}

// presetKeepSizeMin 目前尺寸 >= 5 mm 時保留，否則帶入預設 20 mm
const presetKeepSizeMin = 5.0

var materialPresets = []MaterialPreset{
	{Key: "al_hard_anodized", Label: "鋁合金 - 硬質陽極", SizeMM: 20, PowerPct: 65, SpeedWord: 450, FreqKHz: 25, HatchStepMM: 0.08, CrossHatch: true},
	{Key: "al_matte_anodized", Label: "鋁合金 - 霧面陽極", SizeMM: 20, PowerPct: 45, SpeedWord: 550, FreqKHz: 40, HatchStepMM: 0.08, CrossHatch: true},
	{Key: "ss_mirror", Label: "不鏽鋼 - 亮面/鏡面", SizeMM: 20, PowerPct: 75, SpeedWord: 250, FreqKHz: 25, HatchStepMM: 0.04, CrossHatch: true},
	{Key: "ss_matte", Label: "不鏽鋼 - 霧面/毛絲", SizeMM: 20, PowerPct: 55, SpeedWord: 380, FreqKHz: 45, HatchStepMM: 0.04, CrossHatch: true},
}

// materialAliases 相容別名 (小寫、空白 / 連字號視為底線)
var materialAliases = map[string]string{
	"aluminum": "al_hard_anodized", "aluminium": "al_hard_anodized", "al": "al_hard_anodized",
	"鋁": "al_hard_anodized", "铝": "al_hard_anodized", "鋁合金": "al_hard_anodized", "铝合金": "al_hard_anodized",
	"hard_anodized": "al_hard_anodized", "anodized": "al_hard_anodized", "硬陽": "al_hard_anodized", "硬質陽極": "al_hard_anodized", "鋁合金硬質陽極": "al_hard_anodized", "鋁合金_硬質陽極": "al_hard_anodized",
	"al_matte": "al_matte_anodized", "matte_anodized": "al_matte_anodized", "anodized_matte": "al_matte_anodized",
	"霧面陽極": "al_matte_anodized", "鋁合金霧面陽極": "al_matte_anodized", "鋁合金_霧面陽極": "al_matte_anodized", "一般陽極": "al_matte_anodized", "噴砂陽極": "al_matte_anodized", "陽極霧面": "al_matte_anodized", "霧陽": "al_matte_anodized",
	"stainless": "ss_matte", "stainless_matte": "ss_matte", "sus": "ss_matte", "ss": "ss_matte",
	"不鏽鋼": "ss_matte", "不锈钢": "ss_matte", "不鏽鋼霧面": "ss_matte", "不鏽鋼毛絲": "ss_matte", "霧面": "ss_matte", "毛絲": "ss_matte", "hairline": "ss_matte",
	"stainless_mirror": "ss_mirror", "不鏽鋼亮面": "ss_mirror", "不鏽鋼鏡面": "ss_mirror", "不锈钢镜面": "ss_mirror", "鏡面": "ss_mirror", "亮面": "ss_mirror", "mirror": "ss_mirror",
}

func init() {
	for i := range materialPresets {
		p := &materialPresets[i]
		mode := "X"
		if p.CrossHatch {
			mode = "X+Y"
		}
		p.Summary = fmt.Sprintf("%g%% | S:%d | %gkHz | %gmm | %s", p.PowerPct, p.SpeedWord, p.FreqKHz, p.HatchStepMM, mode)
	}
}

func normPresetKey(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	return strings.NewReplacer(" ", "_", "-", "_", "/", "_").Replace(s)
}

// presetByKey 依官方 key 或相容別名查詢
func presetByKey(key string) (MaterialPreset, bool) {
	k := normPresetKey(key)
	if a, ok := materialAliases[k]; ok {
		k = a
	}
	for _, p := range materialPresets {
		if p.Key == k {
			return p, true
		}
	}
	return MaterialPreset{}, false
}

// materialDefaultParams 依 Odoo 的 material / surface 文字推定官方 30W 預設：
// 不鏽鋼 + 鏡面 / 亮面 / 拋光 → ss_mirror；其他不鏽鋼 → ss_matte；
// 鋁 + 霧面 / 噴砂 / 一般陽極 → al_matte_anodized；其他鋁 → al_hard_anodized
func materialDefaultParams(material, surface string) (MaterialPreset, bool) {
	if p, ok := presetByKey(material); ok && strings.TrimSpace(surface) == "" {
		return p, true
	}
	mat := strings.ToUpper(strings.TrimSpace(material))
	all := mat + " " + strings.ToUpper(surface)
	has := func(s string, subs ...string) bool {
		for _, x := range subs {
			if strings.Contains(s, x) {
				return true
			}
		}
		return false
	}
	isSS := has(mat, "SUS", "不鏽鋼", "不锈钢", "STAINLESS", "白鐵")
	isAL := strings.HasPrefix(mat, "AL") || strings.HasPrefix(mat, "A5") || strings.HasPrefix(mat, "A6") || strings.HasPrefix(mat, "A7") ||
		has(mat, "ALUM", "鋁", "铝") || has(all, "陽極", "阳极", "ANODIZ")
	switch {
	case isSS && has(all, "鏡", "镜", "亮面", "MIRROR", "拋光", "抛光", "POLISH", "#8"):
		return presetByKey("ss_mirror")
	case isSS:
		return presetByKey("ss_matte")
	case isAL && !has(all, "硬質", "硬质", "硬陽", "HARD") && has(all, "霧", "雾", "噴砂", "喷砂", "一般陽極", "MATTE"):
		return presetByKey("al_matte_anodized")
	case isAL:
		return presetByKey("al_hard_anodized")
	}
	if p, ok := presetByKey(material); ok {
		return p, true
	}
	return MaterialPreset{}, false
}

// enqueueDefaults 新項目的預設：官方 30W 預設優先；銅 / 其他沿用舊值
func enqueueDefaults(material, surface string) MaterialPreset {
	if p, ok := materialDefaultParams(material, surface); ok {
		return p
	}
	m := strings.ToUpper(material)
	if strings.Contains(m, "銅") || strings.Contains(m, "铜") || strings.HasPrefix(strings.TrimSpace(m), "CU") || strings.Contains(m, "BRASS") {
		return MaterialPreset{PowerPct: 90, SpeedWord: 600, HatchStepMM: 0.03, CrossHatch: true}
	}
	return MaterialPreset{PowerPct: 70, SpeedWord: 900, HatchStepMM: qrDefaultHatchMM, CrossHatch: true}
}

// presetMatches 項目雷射參數 (不含尺寸) 是否仍等於該預設
func presetMatches(it *QueueItem, p MaterialPreset) bool {
	eq := func(a, b float64) bool { return math.Abs(a-b) < 1e-9 }
	cross := it.CrossHatch == nil || *it.CrossHatch
	border := it.NoBorder != nil && *it.NoBorder
	return eq(it.PowerPct, p.PowerPct) && it.SpeedWord == p.SpeedWord && eq(it.FreqKHz, p.FreqKHz) &&
		eq(it.HatchStepMM, p.HatchStepMM) && cross == p.CrossHatch && border == p.NoBorder
}
