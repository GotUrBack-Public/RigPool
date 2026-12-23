package proc

import (
	"fmt"
	"os"
	"strings"
)

// pidAlive treats zombies as dead: in containers nobody may reap them.
func pidAlive(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	_, rest, _ := strings.Cut(string(b), ") ")
	return !strings.HasPrefix(rest, "Z")
}
