package flashalgo

import (
	"slices"
	"testing"
)

// Parts outside the catalog must not borrow another sub-family's preset and algorithm.
func TestUnlistedPartsDoNotFallBackToAnotherSubfamily(t *testing.T) {
	for part, keyword := range map[string]string{
		"STM32H7A3ZI": "STM32H7A-B3",
		"STM32H723ZG": "STM32H72x-73x",
		"STM32L452RE": "STM32L4xx",
	} {
		if c, ok := LookupChip(part); ok {
			t.Errorf("LookupChip(%s) returned %s", part, c.ID)
		}
		c, ok := CustomChipPreset(part)
		if !ok || !c.strictAlgo || !slices.Contains(c.AlgoKeywords, keyword) {
			t.Errorf("CustomChipPreset(%s) = %+v, %v", part, c, ok)
		}
	}
	if c, ok := LookupChip("STM32F407VET6"); !ok || c.ID == "" {
		t.Error("a listed sub-family must still resolve from a full part number")
	}
}
