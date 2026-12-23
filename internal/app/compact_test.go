package app

import (
	"strings"
	"testing"
)

func TestCompactCursorKey(t *testing.T) {
	for _, value := range []string{"", "abc", strings.Repeat("xx", 32), strings.Repeat("00", 32), strings.Repeat("A1", 32)} {
		t.Setenv("INVISI_RPC_COMPACT_CURSOR_KEY", value)
		got, err := compactCursorKey()
		if value == strings.Repeat("A1", 32) {
			if err != nil || got[0] != 0xA1 || got[31] != 0xA1 {
				t.Fatal("valid cursor key refused")
			}
		} else if err == nil || (value != "" && strings.Contains(err.Error(), value)) {
			t.Fatal("invalid cursor key accepted or leaked")
		}
	}
}
