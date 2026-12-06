package preview

import (
	"bytes"
	"encoding/hex"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Proc is where /proc is; tests point it elsewhere.
var Proc = "/proc"

// Port is a TCP port a session's process listens on.
type Port struct {
	Port int    `json:"port"`
	Proc string `json:"proc"` // the process's name, e.g. node
}

// Listening finds the TCP ports that the processes under pids (a session's
// panes, and everything they started) listen on and that 127.0.0.1 reaches.
// Linux only (/proc); elsewhere it is empty.
func Listening(pids []int) []Port {
	sockets := listenSockets()
	if len(sockets) == 0 || len(pids) == 0 {
		return []Port{}
	}
	children := childMap()
	seen := map[int]bool{}
	found := map[int]string{}
	stack := append([]int(nil), pids...)
	for len(stack) > 0 && len(seen) < 10000 {
		pid := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[pid] {
			continue
		}
		seen[pid] = true
		stack = append(stack, children[pid]...)
		dir := filepath.Join(Proc, strconv.Itoa(pid), "fd")
		fds, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, fd := range fds {
			link, err := os.Readlink(filepath.Join(dir, fd.Name()))
			if err != nil || !strings.HasPrefix(link, "socket:[") {
				continue
			}
			port, ok := sockets[strings.TrimSuffix(strings.TrimPrefix(link, "socket:["), "]")]
			if !ok {
				continue
			}
			if _, have := found[port]; !have {
				comm, _ := os.ReadFile(filepath.Join(Proc, strconv.Itoa(pid), "comm"))
				found[port] = strings.TrimSpace(string(comm))
			}
		}
	}
	out := make([]Port, 0, len(found))
	for p, name := range found {
		if name == "claude" {
			continue // Claude Code's own listener, not something to look at
		}
		out = append(out, Port{Port: p, Proc: name})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Port < out[j].Port })
	return out
}

// listenSockets maps the inode of every listening TCP socket bound to
// loopback or to every address (so 127.0.0.1 reaches it) to its port.
func listenSockets() map[string]int {
	out := map[string]int{}
	for _, f := range []string{"tcp", "tcp6"} {
		b, err := os.ReadFile(filepath.Join(Proc, "net", f))
		if err != nil {
			continue
		}
		for i, line := range strings.Split(string(b), "\n") {
			fields := strings.Fields(line)
			// sl local rem st tx:rx tr:when retrnsmt uid timeout inode
			if i == 0 || len(fields) < 10 || fields[3] != "0A" { // 0A: LISTEN
				continue
			}
			hexIP, hexPort, ok := strings.Cut(fields[1], ":")
			if !ok {
				continue
			}
			port, err := strconv.ParseUint(hexPort, 16, 16)
			ip := procIP(hexIP)
			if err != nil || ip == nil || !(ip.IsLoopback() || ip.IsUnspecified()) {
				continue
			}
			out[fields[9]] = int(port)
		}
	}
	return out
}

// procIP decodes an address of /proc/net/tcp{,6}: 32-bit words in the
// host's (little-endian) byte order.
func procIP(s string) net.IP {
	b, err := hex.DecodeString(s)
	if err != nil || len(b)%4 != 0 || (len(b) != 4 && len(b) != 16) {
		return nil
	}
	for i := 0; i < len(b); i += 4 {
		b[i], b[i+1], b[i+2], b[i+3] = b[i+3], b[i+2], b[i+1], b[i]
	}
	return net.IP(b)
}

// childMap reads every process's parent.
func childMap() map[int][]int {
	children := map[int][]int{}
	ents, _ := os.ReadDir(Proc)
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		stat, err := os.ReadFile(filepath.Join(Proc, e.Name(), "stat"))
		if err != nil {
			continue
		}
		// "pid (comm) state ppid ...": comm may hold spaces and parentheses
		i := bytes.LastIndexByte(stat, ')')
		if i < 0 {
			continue
		}
		f := strings.Fields(string(stat[i+1:]))
		if len(f) < 2 {
			continue
		}
		ppid, _ := strconv.Atoi(f[1])
		children[ppid] = append(children[ppid], pid)
	}
	return children
}
