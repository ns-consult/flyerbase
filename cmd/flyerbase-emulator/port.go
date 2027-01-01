package main

import (
	"fmt"
	"math/rand/v2"
	"net"
	"strconv"
	"sync"
)

const firstPort, lastPort = 20000, 32767

var givenPorts sync.Map // what freePort has given out

// freePort finds a port at 127.0.0.1 for a program that takes it a little later,
// such as Postgres or a function's. Port 0 wouldn't do: what it gives comes from
// the range that every connection and every other program with a port 0 draws
// from, and one of them can have it by then. This range is below that: it starts
// at 32768 on Linux, and at 49152 on macOS and Windows.
func freePort() (int, error) {
	for range 200 {
		port := firstPort + rand.IntN(lastPort-firstPort+1) //nolint:gosec // nothing secret
		if _, given := givenPorts.LoadOrStore(port, true); given {
			continue
		}
		ln, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			continue
		}
		return port, ln.Close()
	}
	return 0, fmt.Errorf("no free port found between %d and %d", firstPort, lastPort)
}
