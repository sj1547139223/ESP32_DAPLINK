package flashalgo

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// ChipPreset defines a selectable ARM Cortex-M MCU model, its memory geometry,
// built-in direct driver support, and online CMSIS-Pack mapping.
type ChipPreset struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Vendor           string   `json:"vendor"`
	Series           string   `json:"series"`
	Core             string   `json:"core"`
	FlashBase        uint32   `json:"flashBase"`
	FlashSizeKB      uint32   `json:"flashSizeKB"`
	RAMBase          uint32   `json:"ramBase"`
	RAMSize          uint32   `json:"ramSize"`
	OBKind           string   `json:"obKind"`           // matches dap.OptionByteKind values
	HasBuiltinDirect bool     `json:"hasBuiltinDirect"` // true if built-in direct register flasher supports this MCU without .FLM
	AlgoKeywords     []string `json:"algoKeywords"`
	PackID           string   `json:"packId"`
	PullFilter       string   `json:"pullFilter,omitempty"`

	// strictAlgo rejects a pulled pack whose FLM names match no keyword instead of taking the first one.
	strictAlgo bool
}

// AlgorithmResolution reports the automatically chosen flashing algorithm strategy for a chip.
type AlgorithmResolution struct {
	Chip        ChipPreset  `json:"chip"`
	Strategy    string      `json:"strategy"` // "local_flm" | "builtin_direct" | "pulled_flm" | "unavailable"
	AlgoID      string      `json:"algoId"`   // cached FLM ID or "builtin"
	Algo        *CachedAlgo `json:"algo,omitempty"`
	PulledCount int         `json:"pulledCount,omitempty"`
	Message     string      `json:"message"`
}

// CuratedChipCatalog returns the built-in selectable MCU catalog across major ARM Cortex-M families.
func CuratedChipCatalog() []ChipPreset {
	return []ChipPreset{
		// --- STM32F0 (built-in direct supported) ---
		{ID: "STM32F030F4", Name: "STM32F030F4 / F030K6 (16-32KB)", Vendor: "STMicroelectronics", Series: "STM32F0", Core: "Cortex-M0", FlashBase: 0x08000000, FlashSizeKB: 32, RAMBase: 0x20000000, RAMSize: 4 * 1024, OBKind: "stm32f1", HasBuiltinDirect: true, AlgoKeywords: []string{"STM32F0xx_32", "STM32F0xx_16", "STM32F0xx_64", "STM32F0xx"}, PackID: "Keil.STM32F0xx_DFP", PullFilter: "STM32F0xx_"},
		{ID: "STM32F030C8", Name: "STM32F030C8 / F030R8 / F051C8 (64KB)", Vendor: "STMicroelectronics", Series: "STM32F0", Core: "Cortex-M0", FlashBase: 0x08000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 8 * 1024, OBKind: "stm32f1", HasBuiltinDirect: true, AlgoKeywords: []string{"STM32F0xx_64", "STM32F0xx"}, PackID: "Keil.STM32F0xx_DFP", PullFilter: "STM32F0xx_64"},
		{ID: "STM32F072CB", Name: "STM32F070RB / F072CB (128KB)", Vendor: "STMicroelectronics", Series: "STM32F0", Core: "Cortex-M0", FlashBase: 0x08000000, FlashSizeKB: 128, RAMBase: 0x20000000, RAMSize: 16 * 1024, OBKind: "stm32f1", HasBuiltinDirect: true, AlgoKeywords: []string{"STM32F0xx_128", "STM32F0xx"}, PackID: "Keil.STM32F0xx_DFP", PullFilter: "STM32F0xx_128"},
		{ID: "STM32F030RC", Name: "STM32F030RC / F091RC (256KB)", Vendor: "STMicroelectronics", Series: "STM32F0", Core: "Cortex-M0", FlashBase: 0x08000000, FlashSizeKB: 256, RAMBase: 0x20000000, RAMSize: 32 * 1024, OBKind: "stm32f1", HasBuiltinDirect: true, AlgoKeywords: []string{"STM32F0xx_256", "STM32F0xx"}, PackID: "Keil.STM32F0xx_DFP", PullFilter: "STM32F0xx_256"},

		// --- STM32F1 (built-in direct supported) ---
		{ID: "STM32F103C6", Name: "STM32F103C6 / T6 (32KB Low)", Vendor: "STMicroelectronics", Series: "STM32F1", Core: "Cortex-M3", FlashBase: 0x08000000, FlashSizeKB: 32, RAMBase: 0x20000000, RAMSize: 10 * 1024, OBKind: "stm32f1", HasBuiltinDirect: true, AlgoKeywords: []string{"STM32F10x_128", "STM32F10x_32", "STM32F10x"}, PackID: "Keil.STM32F1xx_DFP", PullFilter: "STM32F10x_128"},
		{ID: "STM32F103C8", Name: "STM32F103C8T6 / R8T6 (64KB Med)", Vendor: "STMicroelectronics", Series: "STM32F1", Core: "Cortex-M3", FlashBase: 0x08000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 20 * 1024, OBKind: "stm32f1", HasBuiltinDirect: true, AlgoKeywords: []string{"STM32F10x_128", "STM32F10x"}, PackID: "Keil.STM32F1xx_DFP", PullFilter: "STM32F10x_128"},
		{ID: "STM32F103CB", Name: "STM32F103CBT6 / RBT6 (128KB Med)", Vendor: "STMicroelectronics", Series: "STM32F1", Core: "Cortex-M3", FlashBase: 0x08000000, FlashSizeKB: 128, RAMBase: 0x20000000, RAMSize: 20 * 1024, OBKind: "stm32f1", HasBuiltinDirect: true, AlgoKeywords: []string{"STM32F10x_128", "STM32F10x"}, PackID: "Keil.STM32F1xx_DFP", PullFilter: "STM32F10x_128"},
		{ID: "STM32F103RC", Name: "STM32F103RCT6 / VCT6 (256KB High)", Vendor: "STMicroelectronics", Series: "STM32F1", Core: "Cortex-M3", FlashBase: 0x08000000, FlashSizeKB: 256, RAMBase: 0x20000000, RAMSize: 48 * 1024, OBKind: "stm32f1", HasBuiltinDirect: true, AlgoKeywords: []string{"STM32F10x_512", "STM32F10x"}, PackID: "Keil.STM32F1xx_DFP", PullFilter: "STM32F10x_512"},
		{ID: "STM32F103VE", Name: "STM32F103VET6 / ZET6 (512KB High)", Vendor: "STMicroelectronics", Series: "STM32F1", Core: "Cortex-M3", FlashBase: 0x08000000, FlashSizeKB: 512, RAMBase: 0x20000000, RAMSize: 64 * 1024, OBKind: "stm32f1", HasBuiltinDirect: true, AlgoKeywords: []string{"STM32F10x_512", "STM32F10x"}, PackID: "Keil.STM32F1xx_DFP", PullFilter: "STM32F10x_512"},
		{ID: "STM32F105RC", Name: "STM32F105 / F107 (256KB Connectivity)", Vendor: "STMicroelectronics", Series: "STM32F1", Core: "Cortex-M3", FlashBase: 0x08000000, FlashSizeKB: 256, RAMBase: 0x20000000, RAMSize: 64 * 1024, OBKind: "stm32f1", HasBuiltinDirect: true, AlgoKeywords: []string{"STM32F10x_CL", "STM32F10x_512", "STM32F10x"}, PackID: "Keil.STM32F1xx_DFP", PullFilter: "STM32F10x_CL"},

		// --- STM32C0 (official Pack has no *_OPT.FLM; native direct OBKindSTM32G0 supported) ---
		{ID: "STM32C031C6", Name: "STM32C011 / C031C6 (32KB)", Vendor: "STMicroelectronics", Series: "STM32C0", Core: "Cortex-M0+", FlashBase: 0x08000000, FlashSizeKB: 32, RAMBase: 0x20000000, RAMSize: 12 * 1024, OBKind: "stm32g0", HasBuiltinDirect: true, AlgoKeywords: []string{"STM32C0x_32", "STM32C0x"}, PackID: "Keil.STM32C0xx_DFP", PullFilter: "32"},
		{ID: "STM32C071RB", Name: "STM32C071CB / RB (128KB)", Vendor: "STMicroelectronics", Series: "STM32C0", Core: "Cortex-M0+", FlashBase: 0x08000000, FlashSizeKB: 128, RAMBase: 0x20000000, RAMSize: 24 * 1024, OBKind: "stm32g0", HasBuiltinDirect: true, AlgoKeywords: []string{"STM32C0x_128", "STM32C0x"}, PackID: "Keil.STM32C0xx_DFP", PullFilter: "128"},

		// --- STM32G0 (built-in direct supported) ---
		{ID: "STM32G030F6", Name: "STM32G030F6 / K6 (32KB)", Vendor: "STMicroelectronics", Series: "STM32G0", Core: "Cortex-M0+", FlashBase: 0x08000000, FlashSizeKB: 32, RAMBase: 0x20000000, RAMSize: 8 * 1024, OBKind: "stm32g0", HasBuiltinDirect: true, AlgoKeywords: []string{"STM32G0x_64", "STM32G0xx_64", "STM32G0"}, PackID: "Keil.STM32G0xx_DFP", PullFilter: "64"},
		{ID: "STM32G030C8", Name: "STM32G030C8 / G031G8 (64KB)", Vendor: "STMicroelectronics", Series: "STM32G0", Core: "Cortex-M0+", FlashBase: 0x08000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 8 * 1024, OBKind: "stm32g0", HasBuiltinDirect: true, AlgoKeywords: []string{"STM32G0x_64", "STM32G0xx_64", "STM32G0"}, PackID: "Keil.STM32G0xx_DFP", PullFilter: "64"},
		{ID: "STM32G070RB", Name: "STM32G070RB / G071RB (128KB)", Vendor: "STMicroelectronics", Series: "STM32G0", Core: "Cortex-M0+", FlashBase: 0x08000000, FlashSizeKB: 128, RAMBase: 0x20000000, RAMSize: 36 * 1024, OBKind: "stm32g0", HasBuiltinDirect: true, AlgoKeywords: []string{"STM32G0x_128", "STM32G0xx_128", "STM32G0"}, PackID: "Keil.STM32G0xx_DFP", PullFilter: "128"},
		{ID: "STM32G0B1RE", Name: "STM32G0B0 / G0B1 (512KB)", Vendor: "STMicroelectronics", Series: "STM32G0", Core: "Cortex-M0+", FlashBase: 0x08000000, FlashSizeKB: 512, RAMBase: 0x20000000, RAMSize: 128 * 1024, OBKind: "stm32g0", HasBuiltinDirect: true, AlgoKeywords: []string{"STM32G0Bx", "STM32G0x_512", "STM32G0"}, PackID: "Keil.STM32G0xx_DFP", PullFilter: "512"},

		// --- STM32F2 / F3 ---
		{ID: "STM32F207ZG", Name: "STM32F205 / F207 (1024KB)", Vendor: "STMicroelectronics", Series: "STM32F2", Core: "Cortex-M3", FlashBase: 0x08000000, FlashSizeKB: 1024, RAMBase: 0x20000000, RAMSize: 128 * 1024, OBKind: "stm32f4", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32F2xx_1024", "STM32F2xx"}, PackID: "Keil.STM32F2xx_DFP", PullFilter: "STM32F2xx_1024"},
		{ID: "STM32F303CB", Name: "STM32F303CB / CC (128-256KB)", Vendor: "STMicroelectronics", Series: "STM32F3", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 256, RAMBase: 0x20000000, RAMSize: 40 * 1024, OBKind: "stm32f1", HasBuiltinDirect: true, AlgoKeywords: []string{"STM32F3xx_256", "STM32F3xx"}, PackID: "Keil.STM32F3xx_DFP", PullFilter: "STM32F3xx_256"},
		{ID: "STM32F303VE", Name: "STM32F303VE / ZE (512KB)", Vendor: "STMicroelectronics", Series: "STM32F3", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 512, RAMBase: 0x20000000, RAMSize: 64 * 1024, OBKind: "stm32f1", HasBuiltinDirect: true, AlgoKeywords: []string{"STM32F3xx_512", "STM32F3xx"}, PackID: "Keil.STM32F3xx_DFP", PullFilter: "STM32F3xx_512"},

		// --- STM32F4 (FLM required -> auto-pull when not cached locally!) ---
		{ID: "STM32F401CC", Name: "STM32F401CC / RC (256KB)", Vendor: "STMicroelectronics", Series: "STM32F4", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 256, RAMBase: 0x20000000, RAMSize: 64 * 1024, OBKind: "stm32f4", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32F4xx_256", "STM32F4xx_512", "STM32F4xx"}, PackID: "Keil.STM32F4xx_DFP", PullFilter: "STM32F4xx_256"},
		{ID: "STM32F401RE", Name: "STM32F401RE / F411CE / F446RE (512KB)", Vendor: "STMicroelectronics", Series: "STM32F4", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 512, RAMBase: 0x20000000, RAMSize: 96 * 1024, OBKind: "stm32f4", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32F4xx_512", "STM32F4xx"}, PackID: "Keil.STM32F4xx_DFP", PullFilter: "STM32F4xx_512"},
		{ID: "STM32F407VE", Name: "STM32F405RE / F407VE / F407ZE (512KB)", Vendor: "STMicroelectronics", Series: "STM32F4", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 512, RAMBase: 0x20000000, RAMSize: 128 * 1024, OBKind: "stm32f4", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32F4xx_512", "STM32F4xx_1024", "STM32F4xx"}, PackID: "Keil.STM32F4xx_DFP", PullFilter: "STM32F4xx_512"},
		{ID: "STM32F407VG", Name: "STM32F405RG / F407VG / F407ZG (1024KB)", Vendor: "STMicroelectronics", Series: "STM32F4", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 1024, RAMBase: 0x20000000, RAMSize: 128 * 1024, OBKind: "stm32f4", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32F4xx_1024", "STM32F4xx"}, PackID: "Keil.STM32F4xx_DFP", PullFilter: "STM32F4xx_1024"},
		{ID: "STM32F429ZI", Name: "STM32F429ZI / IG / F439 (2048KB)", Vendor: "STMicroelectronics", Series: "STM32F4", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 2048, RAMBase: 0x20000000, RAMSize: 192 * 1024, OBKind: "stm32f4", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32F4xx_2048", "STM32F4xx"}, PackID: "Keil.STM32F4xx_DFP", PullFilter: "STM32F4xx_2048"},

		// --- STM32F7 ---
		{ID: "STM32F746NG", Name: "STM32F746NG / ZG (1024KB)", Vendor: "STMicroelectronics", Series: "STM32F7", Core: "Cortex-M7", FlashBase: 0x08000000, FlashSizeKB: 1024, RAMBase: 0x20000000, RAMSize: 64 * 1024, OBKind: "stm32f4", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32F7x_1024", "STM32F7x"}, PackID: "Keil.STM32F7xx_DFP", PullFilter: "STM32F7x_1024"},
		{ID: "STM32F767ZI", Name: "STM32F767ZI / IG (2048KB)", Vendor: "STMicroelectronics", Series: "STM32F7", Core: "Cortex-M7", FlashBase: 0x08000000, FlashSizeKB: 2048, RAMBase: 0x20000000, RAMSize: 128 * 1024, OBKind: "stm32f4", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32F7x_2048", "STM32F7x"}, PackID: "Keil.STM32F7xx_DFP", PullFilter: "STM32F7x_2048"},

		// --- STM32G4 ---
		{ID: "STM32G431CB", Name: "STM32G431CB / RB (128KB)", Vendor: "STMicroelectronics", Series: "STM32G4", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 128, RAMBase: 0x20000000, RAMSize: 32 * 1024, OBKind: "stm32g4", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32G4xx_128", "STM32G4xx"}, PackID: "Keil.STM32G4xx_DFP", PullFilter: "STM32G4xx_128"},
		{ID: "STM32G474RE", Name: "STM32G473 / G474 / G491 (512KB)", Vendor: "STMicroelectronics", Series: "STM32G4", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 512, RAMBase: 0x20000000, RAMSize: 128 * 1024, OBKind: "stm32g4", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32G4xx_512", "STM32G4xx"}, PackID: "Keil.STM32G4xx_DFP", PullFilter: "STM32G4xx_512"},

		// --- STM32H7 ---
		{ID: "STM32H750VB", Name: "STM32H750VB / XB (128KB)", Vendor: "STMicroelectronics", Series: "STM32H7", Core: "Cortex-M7", FlashBase: 0x08000000, FlashSizeKB: 128, RAMBase: 0x20000000, RAMSize: 128 * 1024, OBKind: "stm32h7", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32H7x_128k", "STM32H7x_2048", "STM32H7x"}, PackID: "Keil.STM32H7xx_DFP", PullFilter: "STM32H7x_128k"},
		{ID: "STM32H743VI", Name: "STM32H743VI / ZI / H753 (2048KB)", Vendor: "STMicroelectronics", Series: "STM32H7", Core: "Cortex-M7", FlashBase: 0x08000000, FlashSizeKB: 2048, RAMBase: 0x20000000, RAMSize: 128 * 1024, OBKind: "stm32h7", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32H7x_2048", "STM32H7x"}, PackID: "Keil.STM32H7xx_DFP", PullFilter: "STM32H7x_2048"},

		// --- STM32L0 / L4 / L5 / U5 / WL / WB ---
		{ID: "STM32L051C8", Name: "STM32L051C8 / L053 (64KB)", Vendor: "STMicroelectronics", Series: "STM32L0", Core: "Cortex-M0+", FlashBase: 0x08000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 8 * 1024, OBKind: "stm32l0", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32L0xx_64", "STM32L0xx"}, PackID: "Keil.STM32L0xx_DFP", PullFilter: "STM32L0xx_64"},
		{ID: "STM32L071RB", Name: "STM32L071 / L072 / L073 (128-192KB)", Vendor: "STMicroelectronics", Series: "STM32L0", Core: "Cortex-M0+", FlashBase: 0x08000000, FlashSizeKB: 128, RAMBase: 0x20000000, RAMSize: 20 * 1024, OBKind: "stm32l0", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32L0xx_128", "STM32L0xx_192", "STM32L0xx"}, PackID: "Keil.STM32L0xx_DFP", PullFilter: "STM32L0xx_128"},
		{ID: "STM32L431CC", Name: "STM32L431CC / L432KC (256KB)", Vendor: "STMicroelectronics", Series: "STM32L4", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 256, RAMBase: 0x20000000, RAMSize: 64 * 1024, OBKind: "stm32g4", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32L4xx_256", "STM32L4xx"}, PackID: "Keil.STM32L4xx_DFP", PullFilter: "STM32L4xx_256"},
		{ID: "STM32L476RG", Name: "STM32L476RG / VG (1024KB)", Vendor: "STMicroelectronics", Series: "STM32L4", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 1024, RAMBase: 0x20000000, RAMSize: 96 * 1024, OBKind: "stm32g4", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32L4xx_1024", "STM32L4xx"}, PackID: "Keil.STM32L4xx_DFP", PullFilter: "STM32L4xx_1024"},
		{ID: "STM32L552ZE", Name: "STM32L552 / L562 (512KB)", Vendor: "STMicroelectronics", Series: "STM32L5", Core: "Cortex-M33", FlashBase: 0x08000000, FlashSizeKB: 512, RAMBase: 0x20000000, RAMSize: 128 * 1024, OBKind: "stm32u5", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32L5x_512_0800", "STM32L5"}, PackID: "Keil.STM32L5xx_DFP", PullFilter: "0800"},
		{ID: "STM32U575RI", Name: "STM32U575 / U585 (2048KB)", Vendor: "STMicroelectronics", Series: "STM32U5", Core: "Cortex-M33", FlashBase: 0x08000000, FlashSizeKB: 2048, RAMBase: 0x20000000, RAMSize: 128 * 1024, OBKind: "stm32u5", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32U5xx_2M_0800", "STM32U5xx_2M", "STM32U5"}, PackID: "Keil.STM32U5xx_DFP", PullFilter: "2M_0800"},
		{ID: "STM32WLE5JC", Name: "STM32WLE5 / WL55 (256KB)", Vendor: "STMicroelectronics", Series: "STM32WL", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 256, RAMBase: 0x20000000, RAMSize: 64 * 1024, OBKind: "stm32wl", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32WLxx_CM4", "STM32WLExx"}, PackID: "Keil.STM32WLxx_DFP", PullFilter: "CM4"},
		{ID: "STM32WB55RG", Name: "STM32WB55 / WB35 (512KB-1MB)", Vendor: "STMicroelectronics", Series: "STM32WB", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 1024, RAMBase: 0x20000000, RAMSize: 128 * 1024, OBKind: "stm32wl", HasBuiltinDirect: false, AlgoKeywords: []string{"STM32WB5x_M4_1024", "STM32WB5x_M4"}, PackID: "Keil.STM32WBxx_DFP", PullFilter: "M4_1024"},

		// --- GigaDevice GD32 (built-in direct compatible with F1/F303) ---
		{ID: "GD32F103C8", Name: "GD32F103C8 / CB (64-128KB MD)", Vendor: "GigaDevice (兆易创新)", Series: "GD32F10x", Core: "Cortex-M3", FlashBase: 0x08000000, FlashSizeKB: 128, RAMBase: 0x20000000, RAMSize: 20 * 1024, OBKind: "stm32f1", HasBuiltinDirect: true, AlgoKeywords: []string{"GD32F10x_MD", "GD32F10x"}, PackID: "GigaDevice.GD32F10x_DFP", PullFilter: "MD"},
		{ID: "GD32F103RC", Name: "GD32F103RC / VE (256-512KB HD)", Vendor: "GigaDevice (兆易创新)", Series: "GD32F10x", Core: "Cortex-M3", FlashBase: 0x08000000, FlashSizeKB: 512, RAMBase: 0x20000000, RAMSize: 48 * 1024, OBKind: "stm32f1", HasBuiltinDirect: true, AlgoKeywords: []string{"GD32F10x_HD", "GD32F10x"}, PackID: "GigaDevice.GD32F10x_DFP", PullFilter: "HD"},
		{ID: "GD32F303CC", Name: "GD32F303CC / RC / VE (256-512KB HD)", Vendor: "GigaDevice (兆易创新)", Series: "GD32F30x", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 512, RAMBase: 0x20000000, RAMSize: 48 * 1024, OBKind: "stm32f1", HasBuiltinDirect: true, AlgoKeywords: []string{"GD32F30x_HD", "GD32F30x"}, PackID: "GigaDevice.GD32F30x_DFP", PullFilter: "HD"},

		// --- Geehy APM32 & WCH CH32 ---
		{ID: "APM32F103CB", Name: "APM32F103C8 / CB (64-128KB)", Vendor: "Geehy (极海)", Series: "APM32F1", Core: "Cortex-M3", FlashBase: 0x08000000, FlashSizeKB: 128, RAMBase: 0x20000000, RAMSize: 20 * 1024, OBKind: "stm32f1", HasBuiltinDirect: true, AlgoKeywords: []string{"APM32F10x_128", "APM32F10x"}, PackID: "Geehy.APM32F1xx_DFP", PullFilter: "128"},
		{ID: "APM32F103VE", Name: "APM32F103RC / VE (256-512KB)", Vendor: "Geehy (极海)", Series: "APM32F1", Core: "Cortex-M3", FlashBase: 0x08000000, FlashSizeKB: 512, RAMBase: 0x20000000, RAMSize: 64 * 1024, OBKind: "stm32f1", HasBuiltinDirect: true, AlgoKeywords: []string{"APM32F10x_512", "APM32F10x"}, PackID: "Geehy.APM32F1xx_DFP", PullFilter: "512"},
		{ID: "CH32F103C8", Name: "CH32F103C8T6 / R8T6 (64KB)", Vendor: "WCH (沁恒)", Series: "CH32F103", Core: "Cortex-M3", FlashBase: 0x08000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 20 * 1024, OBKind: "stm32f1", HasBuiltinDirect: true, AlgoKeywords: []string{"CH32F10x", "STM32F10x_128"}, PackID: "Keil.STM32F1xx_DFP", PullFilter: "STM32F10x_128"},

		// --- Puya PY32 (FLM required -> auto-pull from Puya official pack!) ---
		{ID: "PY32F002A", Name: "PY32F002A (20KB / 3KB RAM)", Vendor: "Puya (普冉)", Series: "PY32F0", Core: "Cortex-M0+", FlashBase: 0x08000000, FlashSizeKB: 20, RAMBase: 0x20000000, RAMSize: 3 * 1024, OBKind: "py32f0", HasBuiltinDirect: false, AlgoKeywords: []string{"PY32F0xx_20", "PY32F002", "PY32F0xx"}, PackID: "Puya.PY32F0xx_DFP", PullFilter: "20"},
		{ID: "PY32F003", Name: "PY32F003 / PY32F030 (64KB)", Vendor: "Puya (普冉)", Series: "PY32F0", Core: "Cortex-M0+", FlashBase: 0x08000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 8 * 1024, OBKind: "py32f0", HasBuiltinDirect: false, AlgoKeywords: []string{"PY32F0xx_64", "PY32F030", "PY32F0xx"}, PackID: "Puya.PY32F0xx_DFP", PullFilter: "64"},

		// --- WHXY CW32 (Flash starts at 0x00000000; official Pack has no *_OPT.FLM -> native OBKindCW32 supported!) ---
		{ID: "CW32L010", Name: "CW32L010F8 (64KB / 4KB RAM)", Vendor: "WHXY (武汉芯源)", Series: "CW32L0", Core: "Cortex-M0+", FlashBase: 0x00000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 4 * 1024, OBKind: "cw32", HasBuiltinDirect: false, AlgoKeywords: []string{"FlashCW32L010", "CW32L010"}, PackID: "WHXY.CW32L010_DFP", strictAlgo: true},
		{ID: "CW32L011", Name: "CW32L011K8 (64KB / 6KB RAM)", Vendor: "WHXY (武汉芯源)", Series: "CW32L0", Core: "Cortex-M0+", FlashBase: 0x00000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 6 * 1024, OBKind: "cw32", HasBuiltinDirect: false, AlgoKeywords: []string{"FlashCW32L011", "CW32L011"}, PackID: "WHXY.CW32L011_DFP", strictAlgo: true},
		{ID: "CW32L012", Name: "CW32L012F8 (64KB / 8KB RAM)", Vendor: "WHXY (武汉芯源)", Series: "CW32L0", Core: "Cortex-M0+", FlashBase: 0x00000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 8 * 1024, OBKind: "cw32", HasBuiltinDirect: false, AlgoKeywords: []string{"FlashCW32L012", "CW32L012"}, PackID: "WHXY.CW32L012_DFP", strictAlgo: true},
		{ID: "CW32F030", Name: "CW32F030C8 (64KB / 8KB RAM)", Vendor: "WHXY (武汉芯源)", Series: "CW32F0", Core: "Cortex-M0+", FlashBase: 0x00000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 8 * 1024, OBKind: "cw32", HasBuiltinDirect: false, AlgoKeywords: []string{"FlashCW32F030", "CW32F030"}, PackID: "WHXY.CW32F030_DFP", strictAlgo: true},

		// --- Nationstech / NSING N32 (32-bit word Option-Byte driver OBKindN32 + official HTTPS CMSIS-Packs!) ---
		{ID: "N32G455RE", Name: "N32G455 / N32G457 / N32G452 (256-512KB)", Vendor: "Nationstech / NSING (国民技术)", Series: "N32G45x", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 512, RAMBase: 0x20000000, RAMSize: 144 * 1024, OBKind: "n32", HasBuiltinDirect: false, AlgoKeywords: []string{"N32G45x", "N32G45"}, PackID: "NSING.N32G45x_DFP", PullFilter: "N32G45x"},
		{ID: "N32G435CB", Name: "N32G435 / N32G432 (128KB)", Vendor: "Nationstech / NSING (国民技术)", Series: "N32G43x", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 128, RAMBase: 0x20000000, RAMSize: 32 * 1024, OBKind: "n32", HasBuiltinDirect: false, AlgoKeywords: []string{"N32G43x", "N32G43"}, PackID: "NSING.N32G43x_DFP", PullFilter: "N32G43x"},
		{ID: "N32G430C8", Name: "N32G430C8 / K8 (64KB)", Vendor: "Nationstech / NSING (国民技术)", Series: "N32G430", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 16 * 1024, OBKind: "n32", HasBuiltinDirect: false, AlgoKeywords: []string{"N32G430"}, PackID: "NSING.N32G430_DFP", PullFilter: "N32G430"},
		{ID: "N32L406CB", Name: "N32L406 / N32L403 (128KB)", Vendor: "Nationstech / NSING (国民技术)", Series: "N32L40x", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 128, RAMBase: 0x20000000, RAMSize: 24 * 1024, OBKind: "n32", HasBuiltinDirect: false, AlgoKeywords: []string{"N32L40x", "N32L40"}, PackID: "NSING.N32L40x_DFP", PullFilter: "N32L40x"},
		{ID: "N32G031C8", Name: "N32G031 / N32G030 / N32G003 (32-64KB)", Vendor: "Nationstech / NSING (国民技术)", Series: "N32G031", Core: "Cortex-M0", FlashBase: 0x08000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 8 * 1024, OBKind: "n32", HasBuiltinDirect: false, AlgoKeywords: []string{"N32G031x", "N32G003x", "N32G031"}, PackID: "NSING.N32G031_DFP", PullFilter: "N32G031"},

		// --- HDSC / XHSC HC32 (Flash starts at 0x00000000; official HTTPS Packs + native EFM/M0P_FLASH WRP drivers!) ---
		{ID: "HC32F460JE", Name: "HC32F460JE / PE / KE (256-512KB)", Vendor: "HDSC / XHSC (小华/华大)", Series: "HC32F460", Core: "Cortex-M4", FlashBase: 0x00000000, FlashSizeKB: 512, RAMBase: 0x1FFF8000, RAMSize: 192 * 1024, OBKind: "hc32m4", HasBuiltinDirect: false, AlgoKeywords: []string{"HC32F460_512K", "HC32F460_256K", "HC32F460"}, PackID: "HDSC.HC32F460", PullFilter: "HC32F460_512K,HC32F460_256K"},
		{ID: "HC32F4A0PI", Name: "HC32F4A0PI / ZI / TI (1-2MB)", Vendor: "HDSC / XHSC (小华/华大)", Series: "HC32F4A0", Core: "Cortex-M4", FlashBase: 0x00000000, FlashSizeKB: 2048, RAMBase: 0x1FFE0000, RAMSize: 256 * 1024, OBKind: "hc32m4", HasBuiltinDirect: false, AlgoKeywords: []string{"HC32F4A0_2M", "HC32F4A0_1M", "HC32F4A0"}, PackID: "HDSC.HC32F4A0", PullFilter: "HC32F4A0_2M,HC32F4A0_1M"},
		{ID: "HC32L136K8", Name: "HC32L136 / HC32L130 (64KB)", Vendor: "HDSC / XHSC (小华/华大)", Series: "HC32L136", Core: "Cortex-M0+", FlashBase: 0x00000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 8 * 1024, OBKind: "hc32m0", HasBuiltinDirect: false, AlgoKeywords: []string{"FlashHC32L136", "HC32L136"}, PackID: "HDSC.HC32L136", PullFilter: "HC32L136"},
		{ID: "HC32L196PC", Name: "HC32L196 / HC32L190 (256KB)", Vendor: "HDSC / XHSC (小华/华大)", Series: "HC32L19X", Core: "Cortex-M0+", FlashBase: 0x00000000, FlashSizeKB: 256, RAMBase: 0x20000000, RAMSize: 32 * 1024, OBKind: "hc32m0", HasBuiltinDirect: false, AlgoKeywords: []string{"FlashHC32L19X", "HC32L19X"}, PackID: "HDSC.HC32L19X", PullFilter: "HC32L19X"},
		{ID: "HC32F030J8", Name: "HC32F030 / HC32F005 / HC32F003 (32-64KB)", Vendor: "HDSC / XHSC (小华/华大)", Series: "HC32F030", Core: "Cortex-M0+", FlashBase: 0x00000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 8 * 1024, OBKind: "hc32m0", HasBuiltinDirect: false, AlgoKeywords: []string{"FlashHC32F030", "HC32F030", "HC32F005"}, PackID: "HDSC.HC32F030", PullFilter: "HC32F030"},

		// --- MindMotion MM32 (native OBKindMM32 + official HTTPS CMSIS-Packs!) ---
		{ID: "MM32F103CB", Name: "MM32F103C8 / CB (64-128KB)", Vendor: "MindMotion (灵动微电子)", Series: "MM32F103", Core: "Cortex-M3", FlashBase: 0x08000000, FlashSizeKB: 128, RAMBase: 0x20000000, RAMSize: 20 * 1024, OBKind: "mm32", HasBuiltinDirect: false, AlgoKeywords: []string{"MM32F103x_128", "MM32F103x_64", "MM32F103"}, PackID: "MindMotion.MM32F103x8xB_DFP", PullFilter: "MM32F103"},
		{ID: "MM32F031C6", Name: "MM32F031 / MM32L073 (32-128KB)", Vendor: "MindMotion (灵动微电子)", Series: "MM32F031", Core: "Cortex-M0", FlashBase: 0x08000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 8 * 1024, OBKind: "mm32", HasBuiltinDirect: false, AlgoKeywords: []string{"MM32F031x_64", "MM32F031x_32", "MM32F031"}, PackID: "MindMotion.MM32F031_DFP", PullFilter: "MM32F031"},
		{ID: "MM32F3277G", Name: "MM32F3270 / F3277 / F3273 (256-512KB)", Vendor: "MindMotion (灵动微电子)", Series: "MM32F3270", Core: "Cortex-M3", FlashBase: 0x08000000, FlashSizeKB: 512, RAMBase: 0x20000000, RAMSize: 128 * 1024, OBKind: "mm32", HasBuiltinDirect: false, AlgoKeywords: []string{"MM32F3270_512", "MM32F3270_256", "MM32F3270"}, PackID: "MindMotion.MM32F3270_DFP", PullFilter: "MM32F3270"},
		{ID: "MM32F0144C", Name: "MM32F0140 / F0144 (32-64KB)", Vendor: "MindMotion (灵动微电子)", Series: "MM32F0140", Core: "Cortex-M0", FlashBase: 0x08000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 8 * 1024, OBKind: "mm32", HasBuiltinDirect: false, AlgoKeywords: []string{"MM32F0140_64", "MM32F0140_32", "MM32F0140"}, PackID: "MindMotion.MM32F0140_DFP", PullFilter: "MM32F0140"},
		{ID: "MM32SPIN05", Name: "MM32SPIN05 / SPIN06 / SPIN27 (32-128KB)", Vendor: "MindMotion (灵动微电子)", Series: "MM32SPIN", Core: "Cortex-M0", FlashBase: 0x08000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 8 * 1024, OBKind: "mm32", HasBuiltinDirect: false, AlgoKeywords: []string{"MM32SPIN06", "MM32SPIN05", "MM32SPIN"}, PackID: "MindMotion.MM32SPIN0x_DFP", PullFilter: "MM32SPIN"},

		// --- HKMicrochip HK32 (native OBKindHK32 supporting HK32F030M per-byte OPTER + HK32F030/F103!) ---
		{ID: "HK32F030MF4P6", Name: "HK32F030M (16KB / 2KB RAM)", Vendor: "HKMicrochip (航顺)", Series: "HK32F030M", Core: "Cortex-M0", FlashBase: 0x08000000, FlashSizeKB: 16, RAMBase: 0x20000000, RAMSize: 2 * 1024, OBKind: "hk32", HasBuiltinDirect: false, AlgoKeywords: []string{"HK32F030M", "HK32F030"}, PackID: "HKMicrochip.HK32F030Mxx_DFP", strictAlgo: true},
		{ID: "HK32F030C8", Name: "HK32F030C8 / F030K6 (32-64KB)", Vendor: "HKMicrochip (航顺)", Series: "HK32F030", Core: "Cortex-M0", FlashBase: 0x08000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 10 * 1024, OBKind: "hk32", HasBuiltinDirect: true, AlgoKeywords: []string{"HK32F030", "STM32F0xx_64"}, PackID: "Keil.STM32F0xx_DFP", PullFilter: "STM32F0xx_64"},
		{ID: "HK32F103C8", Name: "HK32F103C8 / CB / VE (64-512KB)", Vendor: "HKMicrochip (航顺)", Series: "HK32F103", Core: "Cortex-M3", FlashBase: 0x08000000, FlashSizeKB: 128, RAMBase: 0x20000000, RAMSize: 20 * 1024, OBKind: "hk32", HasBuiltinDirect: true, AlgoKeywords: []string{"HK32F103", "HK32F10x", "STM32F10x_128"}, PackID: "Keil.STM32F1xx_DFP", PullFilter: "STM32F10x_128"},

		// --- Artery AT32 (native OBKindAT32 covering F403A/F407/F413/F415/F421/F423/F425/F435/F437/WB415!) ---
		{ID: "AT32F403ARGT7", Name: "AT32F403A / AT32F407 (256KB-1MB)", Vendor: "Artery (雅特力)", Series: "AT32F403A", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 1024, RAMBase: 0x20000000, RAMSize: 96 * 1024, OBKind: "at32", HasBuiltinDirect: true, AlgoKeywords: []string{"AT32F403A", "AT32F407", "AT32F403"}, PackID: "ArteryTek.AT32F403A_407_DFP", strictAlgo: true},
		{ID: "AT32F413CBT7", Name: "AT32F413 / AT32F415 / WB415 (128-256KB)", Vendor: "Artery (雅特力)", Series: "AT32F413", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 256, RAMBase: 0x20000000, RAMSize: 32 * 1024, OBKind: "at32", HasBuiltinDirect: true, AlgoKeywords: []string{"AT32F413", "AT32F415", "AT32WB415"}, PackID: "ArteryTek.AT32F413_DFP", strictAlgo: true},
		{ID: "AT32F421C8T7", Name: "AT32F421 / AT32F425 (32-64KB)", Vendor: "Artery (雅特力)", Series: "AT32F421", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 64, RAMBase: 0x20000000, RAMSize: 16 * 1024, OBKind: "at32", HasBuiltinDirect: false, AlgoKeywords: []string{"AT32F421", "AT32F425"}, PackID: "ArteryTek.AT32F421_DFP", strictAlgo: true},
		{ID: "AT32F423RCT7", Name: "AT32F423 (64-256KB)", Vendor: "Artery (雅特力)", Series: "AT32F423", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 256, RAMBase: 0x20000000, RAMSize: 48 * 1024, OBKind: "at32", HasBuiltinDirect: false, AlgoKeywords: []string{"AT32F423"}, PackID: "ArteryTek.AT32F423_DFP", strictAlgo: true},
		{ID: "AT32F435ZMT7", Name: "AT32F435 / AT32F437 (256KB-4MB)", Vendor: "Artery (雅特力)", Series: "AT32F435", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 1024, RAMBase: 0x20000000, RAMSize: 128 * 1024, OBKind: "at32", HasBuiltinDirect: false, AlgoKeywords: []string{"AT32F435", "AT32F437", "AT32F43x"}, PackID: "ArteryTek.AT32F435_437_DFP", strictAlgo: true},

		// --- AGM Micro (ARM Cortex-M4F AGM32PF100/PF200 + RISC-V/FPGA AG32VF awareness) ---
		{ID: "AGM32PF100", Name: "AGM32PF100 / AGM32PF200 (Cortex-M4F, 512KB)", Vendor: "AGM Micro (遨格芯)", Series: "AGM32PF", Core: "Cortex-M4", FlashBase: 0x08000000, FlashSizeKB: 512, RAMBase: 0x20000000, RAMSize: 64 * 1024, OBKind: "agm32", HasBuiltinDirect: false, AlgoKeywords: []string{"AGM32PF100", "AGM32PF200", "AGM32"}, strictAlgo: true},
		{ID: "AG32VF407", Name: "AG32VF407 / AG32VF303 (RISC-V + FPGA · 需专用工具/自定义配置)", Vendor: "AGM Micro (遨格芯)", Series: "AG32VF", Core: "RISC-V + FPGA", FlashBase: 0x80000000, FlashSizeKB: 1024, RAMBase: 0x20000000, RAMSize: 128 * 1024, OBKind: "agm32", HasBuiltinDirect: false, AlgoKeywords: []string{"AG32VF407", "AG32VF303", "AG32VF"}, strictAlgo: true},

		// --- Nordic nRF52 (FLM required -> auto-pull from Nordic pack!) ---
		{ID: "nRF52832", Name: "nRF52832 / nRF52840 (512KB-1MB)", Vendor: "NordicSemiconductor", Series: "nRF52", Core: "Cortex-M4", FlashBase: 0x00000000, FlashSizeKB: 512, RAMBase: 0x20000000, RAMSize: 64 * 1024, OBKind: "nrf52", HasBuiltinDirect: false, AlgoKeywords: []string{"nrf52xxx", "nrf52"}, PackID: "NordicSemiconductor.nRF_DeviceFamilyPack", PullFilter: "nrf52xxx"},

		// --- NXP LPC1700 (FLM required -> auto-pull!) ---
		{ID: "LPC1768", Name: "LPC1768 / LPC1769 (512KB)", Vendor: "NXP", Series: "LPC1700", Core: "Cortex-M3", FlashBase: 0x00000000, FlashSizeKB: 512, RAMBase: 0x10000000, RAMSize: 32 * 1024, OBKind: "none", HasBuiltinDirect: false, AlgoKeywords: []string{"LPC_IAP_512", "LPC17"}, PackID: "Keil.LPC1700_DFP", PullFilter: "512"},
	}
}

var (
	reMCUFamilySub = regexp.MustCompile(`^(stm32|gd32|apm32|ch32|py32|at32|mm32|cw32|n32|hc32|hk32)([a-z][0-9][0-9a-z][0-9])([a-z0-9]*)`)
	reOtherMCUSub  = regexp.MustCompile(`^(nrf[0-9]{5}|lpc[0-9]{4}|mm32spin[0-9]{2,4}|at32wb[0-9]{3}|agm32pf[0-9]{3}|ag32vf[0-9]{3})`)
	reTokenSplit   = regexp.MustCompile(`[^a-z0-9]+`)
)

func parseChipSubfamilyAndKB(part string) (vendorPfx, subKey string, flashKB uint32) {
	s := strings.ToLower(strings.TrimSpace(part))
	if m := reMCUFamilySub.FindStringSubmatch(s); len(m) == 4 {
		vendorPfx = m[1]
		subKey = m[1] + m[2]
		tail := m[3]
		// Standard ST/GD/APM/CH/N32/AT32 pin+density suffix after subfamily (e.g. "vet6" -> pin='v', density='e'=512KB)
		if len(tail) >= 2 && vendorPfx != "py32" && vendorPfx != "cw32" && vendorPfx != "hc32" && vendorPfx != "hk32" {
			// AT32F403A has a leading 'a' before pin+density (e.g. "argt7" -> 'r','g')
			if vendorPfx == "at32" && tail[0] == 'a' && len(tail) >= 3 {
				tail = tail[1:]
			}
			switch tail[1] {
			case '4':
				flashKB = 16
			case '6':
				flashKB = 32
			case '8':
				flashKB = 64
			case 'b':
				flashKB = 128
			case 'c':
				flashKB = 256
			case 'd':
				flashKB = 384
			case 'e':
				flashKB = 512
			case 'f':
				flashKB = 768
			case 'g':
				flashKB = 1024
			case 'h':
				flashKB = 1536
			case 'i':
				flashKB = 2048
			}
		}
		return vendorPfx, subKey, flashKB
	}
	if m := reOtherMCUSub.FindStringSubmatch(s); len(m) == 2 {
		return "", m[1], 0
	}
	return "", "", 0
}

func expandChipAliases(c ChipPreset) []string {
	idLow := strings.ToLower(strings.TrimSpace(c.ID))
	aliases := []string{idLow}
	seen := map[string]bool{idLow: true}

	vendorPfx, subKey, _ := parseChipSubfamilyAndKB(idLow)
	// Strip parenthetical size description like "(512KB)" before splitting aliases.
	namePart := c.Name
	if idx := strings.IndexByte(namePart, '('); idx >= 0 {
		namePart = namePart[:idx]
	}
	for _, rawTok := range reTokenSplit.Split(strings.ToLower(namePart), -1) {
		tok := strings.TrimSpace(rawTok)
		if len(tok) < 2 {
			continue
		}
		cand := tok
		if vendorPfx != "" && !strings.HasPrefix(tok, vendorPfx) {
			if len(tok) >= 4 && tok[0] >= 'a' && tok[0] <= 'z' && tok[1] >= '0' && tok[1] <= '9' {
				// Short subfamily alias like "f407vg", "g0b1", "f411ce"
				cand = vendorPfx + tok
			} else if subKey != "" && len(tok) <= 4 {
				// Short package/density suffix alias like "rc", "zet6", "cb", "t6"
				cand = subKey + tok
			}
		}
		if !seen[cand] {
			seen[cand] = true
			aliases = append(aliases, cand)
		}
	}
	return aliases
}

// LookupChip finds a ChipPreset by exact ID, expanded part-number alias, subfamily + Flash density,
// or series fallback — never mis-matching e.g. STM32F407VET6 to STM32F401CC.
func LookupChip(query string) (ChipPreset, bool) {
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" {
		return ChipPreset{}, false
	}
	list := CuratedChipCatalog()
	for _, c := range list {
		if strings.EqualFold(c.ID, q) {
			return c, true
		}
	}

	_, qSub, qKB := parseChipSubfamilyAndKB(q)

	bestIdx := -1
	bestScore := 0
	for i, c := range list {
		aliases := expandChipAliases(c)
		score := 0

		for _, al := range aliases {
			if q == al {
				if score < 2000 {
					score = 2000
				}
				continue
			}
			// Full part query starting with an exact catalog alias (e.g. "stm32f407vet6" starts with "stm32f407ve")
			if len(al) >= 7 && strings.HasPrefix(q, al) {
				s := 1200 + len(al)*15
				if s > score {
					score = s
				}
			}
			// Short query matching prefix of alias (e.g. "stm32f407" matches "stm32f407vg")
			if len(q) >= 4 && strings.HasPrefix(al, q) {
				s := 900 + len(q)*10
				if s > score {
					score = s
				}
			}
			// Subfamily exact match (e.g. "stm32f407" == "stm32f407", strictly excluding "stm32f401"!)
			if qSub != "" {
				_, alSub, _ := parseChipSubfamilyAndKB(al)
				if alSub != "" && alSub == qSub {
					s := 700
					if s > score {
						score = s
					}
				}
			}
		}

		// A part number whose sub-family is not listed (e.g. H7A3, H723, L452) must not borrow
		// another sub-family's preset: sector layout and algorithm can differ.
		if score == 0 && qSub == "" {
			switch {
			case strings.Contains(strings.ToLower(c.ID), q) || strings.Contains(strings.ToLower(c.Name), q):
				score = 400
			case strings.EqualFold(c.Series, q) || (len(c.Series) >= 4 && strings.HasPrefix(q, strings.ToLower(c.Series))):
				score = 150
			}
		}

		if score > 0 && qKB > 0 {
			if c.FlashSizeKB == qKB {
				score += 120
			} else if c.FlashSizeKB > qKB {
				// Prefer closest larger Flash size if exact density isn't listed
				diff := c.FlashSizeKB - qKB
				if diff <= 512 {
					score += 40
				} else {
					score += 15
				}
			}
		}

		if score > bestScore {
			bestScore = score
			bestIdx = i
		}
	}
	if bestIdx >= 0 {
		return list[bestIdx], true
	}
	return ChipPreset{}, false
}

// CustomChipPreset describes a part number that LookupChip does not list. STM32 parts get their
// family's CMSIS-Pack and the FLM name keywords of their own sub-family; ok is false otherwise.
func CustomChipPreset(query string) (ChipPreset, bool) {
	id := strings.ToUpper(strings.TrimSpace(query))
	pfx, sub, kb := parseChipSubfamilyAndKB(id)
	if pfx != "stm32" || len(sub) < 9 {
		return ChipPreset{}, false
	}
	line := strings.ToUpper(sub[5:]) // e.g. "L452", "H723"
	series := "STM32" + line[:2]
	if kb == 0 {
		kb = 128
	}
	var kws []string
	switch {
	case strings.HasPrefix(line, "H72"), strings.HasPrefix(line, "H73"):
		kws = []string{"STM32H72x-73x", "STM32H730"}
	case strings.HasPrefix(line, "H7A"), strings.HasPrefix(line, "H7B"):
		kws = []string{"STM32H7A-B3", "STM32H7B0"}
	case strings.HasPrefix(line, "F72"), strings.HasPrefix(line, "F73"):
		kws = []string{"STM32F7x2"}
	case strings.HasPrefix(line, "L4R"), strings.HasPrefix(line, "L4S"):
		kws = []string{"STM32L4Rx"}
	case strings.HasPrefix(line, "L4P"), strings.HasPrefix(line, "L4Q"):
		kws = []string{"STM32L4P"}
	case series == "STM32H7":
		kws = []string{fmt.Sprintf("STM32H7x_%d", kb), "STM32H7x"}
	case series == "STM32F7":
		kws = []string{fmt.Sprintf("STM32F7x_%d", kb), "STM32F7x_"}
	case series == "STM32F1":
		kws = []string{"STM32F10x"}
	case series == "STM32G0":
		kws = []string{"STM32G0"}
	case series == "STM32C0":
		kws = []string{fmt.Sprintf("STM32C0x_%d", kb), "STM32C0x"}
	case series == "STM32U5":
		kws = []string{"STM32U5xx", "STM32U59x", "STM32U5"}
	case series == "STM32L5":
		kws = []string{"STM32L5x", "STM32L5"}
	case series == "STM32WL":
		kws = []string{"STM32WLxx_CM4", "STM32WLExx"}
	case series == "STM32WB":
		kws = []string{"STM32WB5x_M4", "STM32WB"}
	default:
		kws = []string{fmt.Sprintf("%sxx_%d", series, kb), series + "xx"}
	}
	obKind := "none"
	switch series {
	case "STM32F0", "STM32F1", "STM32F3":
		obKind = "stm32f1"
	case "STM32F2", "STM32F4", "STM32F7":
		obKind = "stm32f4"
	case "STM32G0", "STM32C0":
		obKind = "stm32g0"
	case "STM32G4", "STM32L4":
		obKind = "stm32g4"
	case "STM32WL", "STM32WB":
		obKind = "stm32wl"
	case "STM32L0":
		obKind = "stm32l0"
	case "STM32U5", "STM32L5":
		obKind = "stm32u5"
	case "STM32H7":
		obKind = "stm32h7"
	}
	return ChipPreset{
		ID:           id,
		Name:         id,
		Vendor:       "STMicroelectronics",
		Series:       series,
		Core:         "Cortex-M",
		FlashBase:    0x08000000,
		FlashSizeKB:  kb,
		RAMBase:      0x20000000,
		RAMSize:      16 * 1024,
		OBKind:       obKind,
		AlgoKeywords: kws,
		PackID:       "Keil." + series + "xx_DFP",
		PullFilter:   strings.Join(kws, ","),
		strictAlgo:   true,
	}, true
}

// MatchChipFromProbe maps auto-probed target metadata (family, name, flashSizeKB) to the closest ChipPreset.
func MatchChipFromProbe(family, name string, flashSizeKB uint32) *ChipPreset {
	famLow := strings.ToLower(strings.TrimSpace(family))
	nameLow := strings.ToLower(strings.TrimSpace(name))
	if famLow == "" && nameLow == "" {
		return nil
	}
	// Collect subfamily tokens present in the probed name (e.g. "STM32F405 / F407 / F415 / F417" -> stm32f405, stm32f407...)
	probeTokens := make(map[string]bool)
	for _, tok := range reTokenSplit.Split(nameLow, -1) {
		if len(tok) >= 4 {
			probeTokens[tok] = true
			if famLow != "" && !strings.HasPrefix(tok, "stm32") && strings.HasPrefix(famLow, "stm32") {
				probeTokens["stm32"+tok] = true
			}
		}
	}

	list := CuratedChipCatalog()
	var best *ChipPreset
	bestScore := -1
	for i := range list {
		c := &list[i]
		score := 0
		if famLow != "" && strings.EqualFold(c.Series, famLow) {
			score += 50
		}
		_, cSub, _ := parseChipSubfamilyAndKB(c.ID)
		subMatch := true
		if strings.Contains(nameLow, strings.ToLower(c.ID)) {
			score += 70
		} else if cSub != "" && (probeTokens[cSub] || strings.Contains(nameLow, cSub)) {
			score += 55
		} else {
			subMatch = false
			for _, al := range expandChipAliases(*c) {
				_, alSub, _ := parseChipSubfamilyAndKB(al)
				if alSub != "" && probeTokens[alSub] {
					score += 45
					subMatch = true
					break
				}
			}
		}
		// Within STM32 / CW32 / AT32 / N32 / HC32 / MM32 / HK32 a series match alone is not enough
		// (e.g. H723 must not get H743, AT32F435 must not get AT32F403A, N32G031 must not get N32G455).
		if !subMatch && (strings.HasPrefix(famLow, "stm32") || strings.HasPrefix(famLow, "cw32") ||
			strings.HasPrefix(famLow, "at32") || strings.HasPrefix(famLow, "n32") ||
			strings.HasPrefix(famLow, "hc32") || strings.HasPrefix(famLow, "mm32") ||
			strings.HasPrefix(famLow, "hk32")) {
			continue
		}
		if flashSizeKB > 0 {
			if c.FlashSizeKB == flashSizeKB {
				score += 35
			} else if c.FlashSizeKB >= flashSizeKB {
				score += 10
			}
		}
		if score > bestScore && score >= 50 {
			bestScore = score
			cp := *c
			best = &cp
		}
	}
	return best
}

// ResolveAlgorithmForChip implements the 3-tier automatic algorithm selection priority:
//  1. Local cached .FLM matching the chip
//  2. Built-in direct register flasher (for STM32F0/F1/F3/G0, GD32F1/F3, APM32F1, CH32F103)
//  3. Automatic online pull from CMSIS-Pack into the local cache when neither local .FLM nor built-in direct exists.
func ResolveAlgorithmForChip(
	ctx context.Context,
	store *AlgoStore,
	chip ChipPreset,
	allowOnlinePull bool,
	progress func(string),
) (AlgorithmResolution, error) {
	if progress == nil {
		progress = func(string) {}
	}
	res := AlgorithmResolution{Chip: chip}

	flashBytes := chip.FlashSizeKB * 1024

	// Tier 1: Local cached .FLM
	if store != nil {
		if best := store.MatchBest(chip.AlgoKeywords, chip.FlashBase, flashBytes); best != nil {
			res.Strategy = "local_flm"
			res.AlgoID = best.ID
			res.Algo = best
			res.Message = fmt.Sprintf("已自动匹配本地缓存算法：%s (%s)", best.FileName, best.DeviceName)
			return res, nil
		}
	}

	// Tier 2: Built-in direct register driver (no internet required!)
	if chip.HasBuiltinDirect {
		res.Strategy = "builtin_direct"
		res.AlgoID = "builtin"
		res.Message = fmt.Sprintf("本地暂未缓存 .FLM，%s 支持内置直驱，已自动选用内置直驱烧录（无需联网）", chip.Name)
		return res, nil
	}

	// Tier 3: Neither local .FLM nor built-in direct exists -> pull from online to local cache!
	if !allowOnlinePull || store == nil {
		res.Strategy = "unavailable"
		res.Message = fmt.Sprintf("本地与内置直驱均不支持 %s，请联网拉取对应 .FLM 烧录算法", chip.Name)
		return res, nil
	}

	packTarget := strings.TrimSpace(chip.PackID)
	hasCatalogMatch := func(q string) (PackCatalogEntry, bool) {
		ms := store.SearchCatalog(q, 5)
		for _, m := range ms {
			if strings.EqualFold(m.ID, q) || strings.EqualFold(m.Name, q) || strings.EqualFold(m.Series, q) {
				return m, true
			}
		}
		if len(ms) > 0 {
			return ms[0], true
		}
		return PackCatalogEntry{}, false
	}

	if packTarget != "" && !strings.HasPrefix(strings.ToLower(packTarget), "http://") && !strings.HasPrefix(strings.ToLower(packTarget), "https://") {
		if _, ok := hasCatalogMatch(packTarget); !ok {
			progress(fmt.Sprintf("正在同步 Keil 官方索引以查找 %s ...", packTarget))
			_, _ = store.RefreshPidxIndex(ctx)
			if _, ok := hasCatalogMatch(packTarget); !ok {
				res.Strategy = "unavailable"
				return res, fmt.Errorf("官方在线索引未收录 %s (%s)，请点击下方「导入本地 .FLM / .pack」或「扫描本机 Keil / Pack」导入该芯片算法", chip.Name, packTarget)
			}
		}
	}
	if packTarget == "" {
		// Try catalog search using series or chip ID
		q := chip.Series
		if q == "" {
			q = chip.ID
		}
		matches := store.SearchCatalog(q, 5)
		if len(matches) == 0 && len(q) >= 6 {
			matches = store.SearchCatalog(q[:6], 5)
		}
		if len(matches) == 0 {
			progress(fmt.Sprintf("正在同步 Keil 官方索引以检索 %s 芯片包...", chip.Name))
			if _, rerr := store.RefreshPidxIndex(ctx); rerr == nil {
				matches = store.SearchCatalog(q, 5)
				if len(matches) == 0 && len(q) >= 6 {
					matches = store.SearchCatalog(q[:6], 5)
				}
			}
		}
		if len(matches) > 0 {
			packTarget = matches[0].PackURL
			if packTarget == "" {
				packTarget = matches[0].ID
			}
		}
	}
	if packTarget == "" {
		res.Strategy = "unavailable"
		return res, fmt.Errorf("未找到芯片 %s 对应的在线 CMSIS-Pack，请在下方手动导入 .FLM 或粘贴下载链接", chip.Name)
	}

	pullFilter := strings.TrimSpace(chip.PullFilter)
	if pullFilter == "" && len(chip.AlgoKeywords) > 0 {
		pullFilter = strings.Join(chip.AlgoKeywords, ",")
	}
	progress(fmt.Sprintf("本地及直驱均无 %s 烧录算法，正在自动从网上拉取 %s 到本地...", chip.Name, packTarget))
	pulled, err := store.PullOnline(ctx, packTarget, pullFilter, progress)
	if err != nil {
		res.Strategy = "unavailable"
		return res, fmt.Errorf("自动拉取 %s 烧录算法失败: %w", chip.Name, err)
	}

	chosen := store.MatchBest(chip.AlgoKeywords, chip.FlashBase, flashBytes)
	if chosen == nil && chip.strictAlgo {
		res.Strategy = "unavailable"
		return res, fmt.Errorf("算法包 %s 中没有适用于 %s 的 .FLM（已下载 %d 个算法），请手动选择或导入正确的 .FLM", packTarget, chip.Name, len(pulled))
	}
	if chosen == nil {
		for i := range pulled {
			if !pulled[i].IsOptionByte {
				cp := pulled[i]
				chosen = &cp
				break
			}
		}
	}
	if chosen == nil && len(pulled) > 0 {
		cp := pulled[0]
		chosen = &cp
	}
	if chosen == nil {
		res.Strategy = "unavailable"
		return res, fmt.Errorf("已下载算法包但未提取到适用于 %s 的主存 .FLM 算法", chip.Name)
	}

	res.Strategy = "pulled_flm"
	res.AlgoID = chosen.ID
	res.Algo = chosen
	res.PulledCount = len(pulled)
	res.Message = fmt.Sprintf("本地与直驱均无该芯片算法，已自动从网上拉取 %d 个算法到本地并选用：%s", len(pulled), chosen.FileName)
	return res, nil
}
