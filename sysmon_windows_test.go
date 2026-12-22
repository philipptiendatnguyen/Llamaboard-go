package main

import (
	"encoding/binary"
	"fmt"
	"testing"
	"unicode/utf16"
)

// An answer of PerfQueryCounterData with two instances, whole and cut off at every byte.
func TestPerfWalk(t *testing.T) {
	b := make([]byte, 72)
	put := func(at int, v uint32) { binary.LittleEndian.PutUint32(b[at:], v) }
	put(4, 1)
	put(16, 777)
	put(52, 4)
	put(68, 2)
	for i, name := range []string{"pid_1_luid_0x0_0xA_phys_0", "luid_0x0_0xB"} {
		n := (8 + 2*len(name) + 2 + 7) &^ 7
		at := len(b)
		b = append(b, make([]byte, n+16)...)
		put(at, uint32(n))
		for k, c := range utf16.Encode([]rune(name)) {
			binary.LittleEndian.PutUint16(b[at+8+2*k:], c)
		}
		put(at+n, 8)
		put(at+n+4, 16)
		put(at+n+8, uint32(100+i))
	}
	for cut := len(b); cut >= 0; cut-- {
		got := []string{}
		at := perfWalk(b[:cut], func(name []byte, v uint64) { got = append(got, fmt.Sprintf("%s=%d", name, v)) })
		if cut == len(b) && (at != 777 || fmt.Sprint(got) != "[pid_1_luid_0x0_0xA_phys_0=100 luid_0x0_0xB=101]") || len(got) > 2 {
			t.Fatal(cut, at, got)
		}
	}
}

func TestGPUsAreNamedAndSoftwareIsLeftOut(t *testing.T) {
	engines := map[string]float64{
		"pid_1_luid_0x00000000_0x0000D3F5_phys_0_eng_0_engtype_3D":      30,
		"pid_2_luid_0x00000000_0x0000D3F5_phys_0_eng_0_engtype_3D":      25,
		"pid_2_luid_0x00000000_0x0000D3F5_phys_0_eng_3_engtype_Compute": 40,
		"pid_1_luid_0x00000000_0x00015187_phys_0_eng_0_engtype_3D":      5,
		"pid_1_luid_0x00000000_0x0001676e_phys_0_eng_0_engtype_3D":      9,
	}
	own := map[string]float64{"luid_0x00000000_0x0000D3F5_phys_0": 6 << 30, "luid_0x00000000_0x00015187_phys_0": 1 << 20}
	shared := map[string]float64{"luid_0x00000000_0x0000D3F5_phys_0": 7, "luid_0x00000000_0x00015187_phys_0": 2 << 30}
	got := foldGPUs(engines, own, shared, map[string]gpuCard{
		"luid_0x00000000_0x0000d3f5": {"Big card", 24 << 30, 16 << 30, false},
		"luid_0x00000000_0x00015187": {"In the processor", 128 << 20, 8 << 30, false},
		"luid_0x00000000_0x0001676e": {"Basic Render Driver", 0, 8 << 30, true},
	})
	if len(got) != 2 {
		t.Fatalf("%+v", got)
	}
	if g := got[0]; g.Name != "Big card" || *g.Util != 55 || *g.Used != 6<<30 || *g.Total != 24<<30 || g.Shared {
		t.Errorf("own memory: %+v", g)
	}
	if g := got[1]; g.Name != "In the processor" || *g.Util != 5 || *g.Used != 2<<30+1<<20 || !g.Shared {
		t.Errorf("shared memory: %+v", g)
	}
	if got := foldGPUs(engines, own, shared, nil); len(got) != 3 || got[0].Name != "GPU" || got[0].Total != nil {
		t.Errorf("unknown cards: %+v", got)
	}
}
