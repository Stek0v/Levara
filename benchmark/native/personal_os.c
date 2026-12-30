// macOS only. Sample outside the load generator to distinguish a late client
// from a late system wakeup. All clocks use mach_absolute_time, in microseconds.
#include <CoreFoundation/CoreFoundation.h>
#include <IOKit/IOKitLib.h>
#include <IOKit/IOBSD.h>
#include <libproc.h>
#include <mach/mach.h>
#include <poll.h>
#include <stdio.h>
#include <stdlib.h>
#include <time.h>

static void task(pid_t pid) {
    struct proc_taskinfo t;
    if (proc_pidinfo(pid, PROC_PIDTASKINFO, 0, &t, sizeof t) != sizeof t)
        exit(3);
    printf(" %d %d %d %llu", t.pti_faults, t.pti_pageins, t.pti_csw, t.pti_resident_size);
}

static long long counter(CFDictionaryRef stats, CFStringRef field) {
    CFNumberRef value = CFDictionaryGetValue(stats, field);
    long long n;
    if (!value || !CFNumberGetValue(value, kCFNumberLongLongType, &n))
        exit(4);
    return n;
}

static uint64_t now(void) { return clock_gettime_nsec_np(CLOCK_UPTIME_RAW) / 1000; }

int main(int argc, char **argv) {
    if (argc != 3) return 1;
    pid_t worker = atoi(argv[1]), model = atoi(argv[2]);
    io_service_t media = IOServiceGetMatchingService(kIOMainPortDefault,
        IOBSDNameMatching(kIOMainPortDefault, 0, "disk0"));
    if (!media) return 2;
    mach_port_t host = mach_host_self();
    struct pollfd stop = {.fd = 0, .events = POLLIN};
    int ready = 0;
    for (;;) {
        uint64_t start = now();
        vm_statistics64_data_t vm;
        mach_msg_type_number_t n = HOST_VM_INFO64_COUNT;
        if (host_statistics64(host, HOST_VM_INFO64, (host_info64_t)&vm, &n)) return 5;
        uint64_t vm_done = now();
        CFDictionaryRef stats = IORegistryEntrySearchCFProperty(media, kIOServicePlane,
            CFSTR("Statistics"), NULL, kIORegistryIterateParents | kIORegistryIterateRecursively);
        if (!stats || CFGetTypeID(stats) != CFDictionaryGetTypeID()) return 6;
        printf("%llu %llu %llu %llu %llu %lld %lld %lld %lld", start,
            vm.swapins, vm.swapouts, vm.compressions, vm.decompressions,
            counter(stats, CFSTR("Operations (Read)")), counter(stats, CFSTR("Operations (Write)")),
            counter(stats, CFSTR("Total Time (Read)")), counter(stats, CFSTR("Total Time (Write)")));
        CFRelease(stats);
        uint64_t disk_done = now();
        task(worker);
        task(model);
        printf(" %llu %llu %llu\n", vm_done, disk_done, now());
        if (!ready++) fprintf(stderr, "ready\n");
        int ret = poll(&stop, 1, 10);
        if (ret < 0) return 7;
        if (ret) break;
    }
    IOObjectRelease(media);
    return 0;
}
