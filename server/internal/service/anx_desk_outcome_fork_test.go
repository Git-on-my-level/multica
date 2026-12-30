package service

import (
	"strings"
	"testing"
)

func TestANXAskIDForms(t *testing.T) {
	for id, want := range map[string]struct{ wait, v1 bool }{
		"event:ev_waiting":                     {true, true},
		"0b9f8a52-1111-4c4c-9a9a-000000000001": {true, false},
		"th_abc123":                            {true, false},
		"":                                     {},
		"event:":                               {},
		"thread:th_abc":                        {},
		"../asks":                              {},
		strings.Repeat("a", 129):               {},
	} {
		if ValidANXAskID(id) != want.wait || ValidANXEventAskID(id) != want.v1 {
			t.Errorf("%q: wait=%v v1=%v, want %+v", id, ValidANXAskID(id), ValidANXEventAskID(id), want)
		}
	}
}

func TestClipDeskTextKeepsRunesWhole(t *testing.T) {
	long := strings.Repeat("é", maxDeskTextRunes+1)
	if got, clipped := clipDeskText(long); !clipped || got != strings.Repeat("é", maxDeskTextRunes) {
		t.Fatal("long text was not clipped at a rune boundary")
	}
	if got, clipped := clipDeskText("short"); clipped || got != "short" {
		t.Fatal("short text changed")
	}
}
