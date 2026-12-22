//go:build darwin && cgo

package main

/*
#include <mach/mach.h>

static int cpu_ticks(unsigned int *ticks) {
	host_cpu_load_info_data_t info;
	mach_msg_type_number_t count = HOST_CPU_LOAD_INFO_COUNT;
	mach_port_t host = mach_host_self();
	kern_return_t r = host_statistics(host, HOST_CPU_LOAD_INFO, (host_info_t)&info, &count);
	mach_port_deallocate(mach_task_self(), host);
	for (int i = 0; r == KERN_SUCCESS && i < CPU_STATE_MAX; i++) {
		ticks[i] = info.cpu_ticks[i];
	}
	return r == KERN_SUCCESS;
}
*/
import "C"

func cpuTimes() (busy, total uint64, ok bool) {
	var t [C.CPU_STATE_MAX]C.uint
	if C.cpu_ticks(&t[0]) == 0 {
		return
	}
	for _, n := range t {
		total += uint64(n)
	}
	return total - uint64(t[C.CPU_STATE_IDLE]), total, true
}
