package main

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"fmt"
	"hash/maphash"
	"maps"
	"regexp"
	"slices"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func cpuTimes() (busy, total uint64, ok bool) {
	var idle, kernel, user windows.Filetime
	r, _, _ := kernel32.NewProc("GetSystemTimes").Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user)))
	n := func(f windows.Filetime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }
	total = n(kernel) + n(user) // kernel time includes idle time
	return total - n(idle), total, r != 0
}

func memory() (total, used uint64) {
	var mem struct {
		Length, Load                                                uint32
		Total, Avail, PageTotal, PageAvail, VirtTotal, VirtAvail, x uint64
	}
	mem.Length = uint32(unsafe.Sizeof(mem))
	if r, _, _ := kernel32.NewProc("GlobalMemoryStatusEx").Call(uintptr(unsafe.Pointer(&mem))); r == 0 {
		return 0, 0
	}
	return mem.Total, mem.Total - mem.Avail
}

// The performance counters behind Task Manager's GPU page. They cover every vendor but no temperature.
// They are read from the provider itself: pdh.dll would load the names of all counters first, which takes 8 MB.
var (
	advapi32 = windows.NewLazySystemDLL("advapi32.dll")
	perfOpen = advapi32.NewProc("PerfOpenQueryHandle")
	perfAdd  = advapi32.NewProc("PerfAddCounters")
	perfRead = advapi32.NewProc("PerfQueryCounterData")

	engineSet = windows.GUID{Data1: 0x978c167d, Data2: 0x4764, Data3: 0x4d9c, Data4: [8]byte{0x98, 0x24, 0x14, 0x74, 0x73, 0x51, 0xdc, 0x81}} // GPU Engine
	memorySet = windows.GUID{Data1: 0xbe2139c7, Data2: 0xab81, Data3: 0x424d, Data4: [8]byte{0xb1, 0x07, 0xd8, 0x7f, 0x7c, 0x93, 0x22, 0xac}} // GPU Adapter Memory

	gpuQuery struct {
		tried                     bool
		engine, dedicated, shared uintptr
		buf                       []byte
		ran, now                  map[uint64]uint64 // work by process and engine at the last look and at this one, in 100 ns
		at                        uint64            // time of the last look, in the same unit
	}
	nameSeed = maphash.MakeSeed()
)

// openCounter returns a query for all instances of one counter, or 0 where Windows does not have it.
func openCounter(set windows.GUID, id uint32) (query uintptr) {
	spec := struct { // PERF_COUNTER_IDENTIFIER and the name of the instance
		set                                              windows.GUID
		status, size, counter, instance, index, reserved uint32
		name                                             [4]uint16
	}{set: set, counter: id, instance: 0xFFFFFFFF, name: [4]uint16{'*'}}
	spec.size = uint32(unsafe.Sizeof(spec))
	if perfOpen.Find() != nil || perfAdd.Find() != nil || perfRead.Find() != nil {
		return 0
	}
	if r, _, _ := perfOpen.Call(0, uintptr(unsafe.Pointer(&query))); r != 0 {
		return 0
	}
	if r, _, _ := perfAdd.Call(query, uintptr(unsafe.Pointer(&spec)), unsafe.Sizeof(spec)); r != 0 || spec.status != 0 {
		return 0
	}
	return query
}

// gpus is called by one sampler at a time.
func gpus() []GPU {
	q := &gpuQuery
	if !q.tried {
		q.tried = true
		q.engine, q.dedicated, q.shared = openCounter(engineSet, 1), openCounter(memorySet, 2), openCounter(memorySet, 3)
		q.ran, q.now = map[uint64]uint64{}, map[uint64]uint64{}
	}
	if q.engine == 0 || q.dedicated == 0 || q.shared == 0 {
		return nil
	}
	clear(q.now)
	engines, at := perfValues(q.engine, func(name []byte, ran uint64) float64 {
		id := maphash.Bytes(nameSeed, name)
		before, known := q.ran[id]
		q.now[id] = ran
		if !known || ran < before { // a rate needs two looks, so the first one shows no load
			return 0
		}
		return float64(ran - before)
	})
	for id := range engines {
		engines[id] *= 100 / float64(max(1, at-q.at))
	}
	q.ran, q.now, q.at = q.now, q.ran, at
	as := func(_ []byte, v uint64) float64 { return float64(v) }
	dedicated, _ := perfValues(q.dedicated, as)
	shared, _ := perfValues(q.shared, as)
	return foldGPUs(engines, dedicated, shared, gpuCards())
}

// perfValues reads a counter for every adapter or engine. Windows counts each process apart, which makes hundreds of
// values, so they are added up without a string for each.
func perfValues(query uintptr, value func(name []byte, v uint64) float64) (out map[string]float64, at uint64) {
	const tooSmall = 8 // ERROR_NOT_ENOUGH_MEMORY
	q, size, r := &gpuQuery, uint32(0), uintptr(tooSmall)
	for try := 0; r == tooSmall && try < 3; try++ {
		if int(size) > len(q.buf) { // some more than asked for, because processes come and go
			q.buf = make([]byte, size+size/4)
		}
		r, _, _ = perfRead.Call(query, uintptr(unsafe.Pointer(unsafe.SliceData(q.buf))), uintptr(len(q.buf)), uintptr(unsafe.Pointer(&size)))
	}
	if r != 0 {
		return nil, 0
	}
	sums := map[string]*float64{}
	at = perfWalk(q.buf[:min(int(size), len(q.buf))], func(name []byte, raw uint64) {
		v := value(name, raw)
		id := name[max(0, bytes.Index(name, []byte("luid_"))):] // without the process
		if sum := sums[string(id)]; sum != nil {
			*sum += v
		} else {
			sums[string(id)] = &v
		}
	})
	out = map[string]float64{}
	for id, sum := range sums {
		out[id] = *sum
	}
	return out, at
}

// perfWalk goes through the answer to a query for one counter of many instances and returns its time in 100 ns.
func perfWalk(b []byte, each func(name []byte, v uint64)) (at uint64) {
	u32 := func(i int) int { return int(binary.LittleEndian.Uint32(b[i:])) }
	const instances = 48 + 16                                // after PERF_DATA_HEADER and PERF_COUNTER_HEADER
	if len(b) < instances+8 || u32(4) != 1 || u32(52) != 4 { // one counter, PERF_MULTIPLE_INSTANCES
		return 0
	}
	name := make([]byte, 0, 128)
	for i, n := instances+8, u32(instances+4); n > 0 && i+8 <= len(b); n-- {
		size := u32(i) // PERF_INSTANCE_HEADER with the name, then PERF_COUNTER_DATA with the value
		data := i + size
		if size < 8 || data+16 > len(b) || u32(data+4) < 16 {
			break
		}
		name = name[:0]
		for k := i + 8; k+1 < data && b[k] != 0; k += 2 { // UTF-16, but always ASCII
			name = append(name, b[k])
		}
		each(name, binary.LittleEndian.Uint64(b[data+8:]))
		i = data + u32(data+4)
	}
	return binary.LittleEndian.Uint64(b[16:])
}

// gpuCard is what DirectX knows about an adapter.
type gpuCard struct {
	name              string
	dedicated, shared float64 // bytes it can use
	software          bool
}

// gpuCards reads the list DirectX keeps of the adapters. It has the ids that the counters use.
func gpuCards() map[string]gpuCard {
	const list = `SOFTWARE\Microsoft\DirectX`
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, list, registry.ENUMERATE_SUB_KEYS)
	if err != nil {
		return nil
	}
	defer k.Close()
	out := map[string]gpuCard{}
	subs, _ := k.ReadSubKeyNames(-1)
	for _, s := range subs {
		a, err := registry.OpenKey(registry.LOCAL_MACHINE, list+`\`+s, registry.QUERY_VALUE)
		if err != nil {
			continue
		}
		num := func(name string) uint64 { v, _, _ := a.GetIntegerValue(name); return v }
		name, _, err := a.GetStringValue("Description")
		if luid := num("AdapterLuid"); err == nil && luid != 0 {
			out[fmt.Sprintf("luid_0x%08x_0x%08x", uint32(luid>>32), uint32(luid))] = gpuCard{name, float64(num("DedicatedVideoMemory")), float64(num("SharedSystemMemory")), num("VendorId") == 0x1414}
		}
		a.Close()
	}
	return out
}

var (
	engineOf  = regexp.MustCompile(`(?i)(luid_0x\w+?_0x\w+?)_phys_\d+_(eng_\d+)`)
	adapterOf = regexp.MustCompile(`(?i)luid_0x\w+?_0x[0-9a-f]+`)
)

// foldGPUs adds up the counters of all processes. A card is as busy as its busiest engine, as in Task Manager.
func foldGPUs(engines, dedicated, shared map[string]float64, cards map[string]gpuCard) []GPU {
	load := map[string]map[string]float64{}
	for k, v := range engines {
		if m := engineOf.FindStringSubmatch(strings.ToLower(k)); m != nil {
			if load[m[1]] == nil {
				load[m[1]] = map[string]float64{}
			}
			load[m[1]][m[2]] += v
		}
	}
	used := func(of map[string]float64, id string) (sum float64) {
		for k, v := range of {
			if adapterOf.FindString(strings.ToLower(k)) == id {
				sum += v
			}
		}
		return
	}
	out := []GPU{}
	for _, id := range slices.Sorted(maps.Keys(load)) {
		card, known := cards[id]
		if card.software {
			continue
		}
		busy := 0.0
		for _, v := range load[id] {
			busy = max(busy, v)
		}
		g := GPU{Name: cmp.Or(card.name, "GPU"), Util: ptr(min(100, busy)), Used: ptr(used(dedicated, id))}
		if known && card.dedicated < 1<<30 { // graphics inside the processor work in the computer's memory
			g.Shared, g.Used, g.Total = true, ptr(*g.Used+used(shared, id)), ptr(card.dedicated+card.shared)
		} else if known {
			g.Total = ptr(card.dedicated)
		}
		out = append(out, g)
	}
	return out
}
