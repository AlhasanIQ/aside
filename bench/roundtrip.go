// Run with go run roundtrip.go on a Unix host. Samples exclude compilation.
package main

import (
	"bytes"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"time"
)

const frameBytes = 256

var frame = bytes.Repeat([]byte("x"), frameBytes)

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func exchange(c net.Conn, buf []byte) {
	n, err := c.Write(frame)
	check(err)
	if n != frameBytes {
		panic("short write")
	}
	_, err = io.ReadFull(c, buf)
	check(err)
	if !bytes.Equal(frame, buf) {
		panic("invalid echo")
	}
}

func connect(path string) net.Conn {
	c, err := net.DialTimeout("unix", path, 5*time.Second)
	check(err)
	return c
}

func serve(path string) {
	l, err := net.Listen("unix", path)
	check(err)
	fmt.Fprintln(os.Stdout, "ready")
	for {
		c, err := l.Accept()
		check(err)
		go func() {
			defer c.Close()
			buf := make([]byte, frameBytes)
			for {
				if _, err := io.ReadFull(c, buf); err != nil {
					return
				}
				if n, err := c.Write(buf); err != nil || n != len(buf) {
					return
				}
			}
		}()
	}
}

func sample(label string, n int, f func()) {
	for i := 0; i < 10; i++ {
		f()
	}
	samples := make([]time.Duration, n)
	for i := range samples {
		start := time.Now()
		f()
		samples[i] = time.Since(start)
	}
	sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
	quantile := func(p float64) time.Duration { return samples[int(math.Ceil(p*float64(n)))-1] }
	fmt.Printf("%-25s n=%d p50=%s p95=%s p99=%s\n", label, n, quantile(.5), quantile(.95), quantile(.99))
}

func main() {
	if len(os.Args) == 3 {
		switch os.Args[1] {
		case "serve":
			serve(os.Args[2])
		case "once":
			c := connect(os.Args[2])
			defer c.Close()
			exchange(c, make([]byte, frameBytes))
		default:
			panic("unknown command")
		}
		return
	}
	dir, err := os.MkdirTemp("", "peer-rtt-")
	check(err)
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "echo.sock")
	bin, err := os.Executable()
	check(err)
	server := exec.Command(bin, "serve", path)
	reader, err := server.StdoutPipe()
	check(err)
	server.Stderr = os.Stderr
	check(server.Start())
	defer func() {
		_ = server.Process.Kill()
		_ = server.Wait()
	}()
	ready := make([]byte, 6)
	_, err = io.ReadFull(reader, ready)
	check(err)
	if string(ready) != "ready\n" {
		panic("server startup failed")
	}
	c := connect(path)
	defer c.Close()
	buf := make([]byte, frameBytes)
	sample("open socket", 10000, func() { exchange(c, buf) })
	sample("new socket", 2000, func() {
		conn := connect(path)
		exchange(conn, buf)
		check(conn.Close())
	})
	sample("new Go CLI and socket", 200, func() {
		command := exec.Command(bin, "once", path)
		command.Stderr = os.Stderr
		check(command.Run())
	})
}
