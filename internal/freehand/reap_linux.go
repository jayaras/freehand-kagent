package freehand

import (
	"bufio"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// reapUserProcesses kills every other process running as this process's real uid. FreeHand starts
// each bash command in a new session, so killing its process group misses the commands, and a
// command left running would keep writing to the workspace during the next turn. Only safe where
// the adapter is the sole intended process for its uid, as in the image.
func reapUserProcesses() {
	self, uid := os.Getpid(), strconv.Itoa(os.Getuid())
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid == self {
			continue
		}
		if processUID(pid) == uid {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

func processUID(pid int) string {
	f, err := os.Open("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return ""
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		if fields := strings.Fields(scanner.Text()); len(fields) >= 2 && fields[0] == "Uid:" {
			return fields[1]
		}
	}
	return ""
}
