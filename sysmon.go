// Load of this computer for the monitor panel. It is only measured when the page asks, so a hidden panel costs nothing.
package main

import (
	"context"
	"net/http"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GPU is one graphics card. A nil value means the system does not report it.
type GPU struct {
	Name   string   `json:"name"`
	Util   *float64 `json:"util"` // percent
	Used   *float64 `json:"used"` // bytes
	Total  *float64 `json:"total"`
	Temp   *float64 `json:"temp"`   // °C
	Shared bool     `json:"shared"` // it has no memory of its own and uses the computer's
}

type System struct {
	CPU     *float64 `json:"cpu"` // percent of all cores since the last look, nil the first time
	Cores   int      `json:"cores"`
	RAM     uint64   `json:"ram"`
	RAMUsed uint64   `json:"ram_used"`
	App     uint64   `json:"app"` // this process, without the window's browser engine
	GPUs    []GPU    `json:"gpus"`
}

type sysmon struct {
	mu          sync.Mutex
	busy, total uint64
	at          time.Time
	last        System
	smi         *string // path of nvidia-smi, empty when there is none
}

func (m *sysmon) sample(ctx context.Context) System {
	m.mu.Lock()
	defer m.mu.Unlock()
	if time.Since(m.at) < 800*time.Millisecond { // several pages can share one look
		return m.last
	}
	s := System{Cores: runtime.NumCPU(), App: rss(), GPUs: []GPU{}}
	s.RAM, s.RAMUsed = memory()
	if busy, total, ok := cpuTimes(); ok {
		if m.total > 0 && total > m.total && busy >= m.busy {
			s.CPU = ptr(min(100, 100*float64(busy-m.busy)/float64(total-m.total)))
		}
		m.busy, m.total = busy, total
	}
	if m.smi == nil {
		p, _ := exec.LookPath("nvidia-smi")
		m.smi = &p
	}
	if *m.smi != "" {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		c := exec.CommandContext(ctx, *m.smi, "--query-gpu=name,utilization.gpu,memory.used,memory.total,temperature.gpu", "--format=csv,noheader,nounits")
		hideWindow(c)
		out, _ := c.Output()
		cancel()
		s.GPUs = append(s.GPUs, parseSMI(string(out))...)
	}
	if len(s.GPUs) == 0 {
		s.GPUs = append(s.GPUs, gpus()...)
	}
	m.last, m.at = s, time.Now()
	return s
}

// parseSMI reads nvidia-smi's CSV. Values a card does not support come as "[N/A]".
func parseSMI(text string) (out []GPU) {
	for _, l := range strings.Split(strings.TrimSpace(text), "\n") {
		f := strings.Split(l, ",")
		if len(f) != 5 {
			continue
		}
		num := func(s string, unit float64) *float64 {
			v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
			if err != nil {
				return nil
			}
			return ptr(v * unit)
		}
		out = append(out, GPU{Name: strings.TrimSpace(f[0]), Util: num(f[1], 1), Used: num(f[2], 1<<20), Total: num(f[3], 1<<20), Temp: num(f[4], 1)})
	}
	return
}

func (s *Server) systemRoutes(m *http.ServeMux) {
	var mon sysmon
	m.HandleFunc("GET /api/system", api(func(r *http.Request) (any, error) { return mon.sample(r.Context()), nil }))
}
