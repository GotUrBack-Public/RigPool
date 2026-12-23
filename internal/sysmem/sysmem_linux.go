package sysmem

import (
	"bufio"
	"errors"
	"fmt"
	"os"
)

// AvailableMiB is the RAM programs can still use without swapping.
func AvailableMiB() (uint64, error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	for sc := bufio.NewScanner(f); sc.Scan(); {
		var kib uint64
		if n, _ := fmt.Sscanf(sc.Text(), "MemAvailable: %d kB", &kib); n == 1 {
			return kib / 1024, nil
		}
	}
	return 0, errors.New("MemAvailable fehlt in /proc/meminfo")
}
