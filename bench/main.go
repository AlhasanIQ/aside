// Command bench measures a real publication: from launching "aside say" in one
// process to the line arriving at a warm "aside watch" in another. It needs
// aside on PATH and works in a temporary state directory.
//
//	go run ./bench -n 200          the local hub
//	go run ./bench -n 200 -hub     through "aside serve" on a loopback port
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

func main() {
	n := flag.Int("n", 200, "number of 256-byte posts")
	viaHub := flag.Bool("hub", false, "measure through a daemon instead of the local state directory")
	flag.Parse()
	if *n < 2 || *n > 999 {
		fmt.Fprintln(os.Stderr, "-n must be between 2 and 999")
		os.Exit(2)
	}
	if err := measure(*n, *viaHub); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func measure(n int, viaHub bool) error {
	root, err := os.MkdirTemp("", "aside-bench-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	env := append(os.Environ(), "ASIDE_HOME="+filepath.Join(root, "client"), "ASIDE_ROOM=", "ASIDE_SEAT=", "ASIDE_PARTICIPANT=", "ASIDE_SESSION=bench", "ASIDE_URL=local")
	if viaHub {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return err
		}
		addr := ln.Addr().String()
		ln.Close()
		daemon := exec.CommandContext(ctx, "aside", "serve", "--listen", addr, "--log", "error")
		daemon.Env = append(os.Environ(), "ASIDE_HOME="+filepath.Join(root, "hub"))
		daemon.Stderr = os.Stderr
		if err = daemon.Start(); err != nil {
			return err
		}
		defer func() { daemon.Process.Signal(os.Interrupt); daemon.Wait() }()
		for i := 0; ; i++ {
			if c, err := net.Dial("tcp", addr); err == nil {
				c.Close()
				break
			} else if i == 100 {
				return fmt.Errorf("the hub did not start: %w", err)
			}
			time.Sleep(20 * time.Millisecond)
		}
		env = append(env, "ASIDE_URL=http://"+addr)
	}
	command := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "aside", args...)
		cmd.Env = env
		cmd.Stderr = os.Stderr
		return cmd
	}
	raw, err := command("--json", "open", "--limit", strconv.Itoa(n+1), "measure publication").Output()
	if err != nil {
		return err
	}
	var room struct{ Room string }
	if err = json.Unmarshal(raw, &room); err != nil {
		return err
	}
	watch := command("--json", "--room", room.Room, "watch", "--after", "1")
	stdout, err := watch.StdoutPipe()
	if err != nil {
		return err
	}
	if err = watch.Start(); err != nil {
		return err
	}
	defer func() { cancel(); watch.Wait() }()
	lines := bufio.NewReader(stdout)
	latencies := make([]time.Duration, 0, n)
	for i := 0; i <= n; i++ {
		body := fmt.Sprintf("%04d", i) + strings.Repeat("x", 252)
		send := command("say", body)
		send.Stdout = io.Discard
		start := time.Now()
		if err = send.Start(); err != nil {
			return err
		}
		line, err := lines.ReadBytes('\n')
		elapsed := time.Since(start)
		if sendErr := send.Wait(); sendErr != nil {
			return sendErr
		}
		if err != nil {
			return err
		}
		var event struct {
			Seq  int
			Text string
		}
		if err = json.Unmarshal(line, &event); err != nil || event.Seq != i+2 || event.Text != body {
			return fmt.Errorf("unexpected publication at %d: %s", i, line)
		}
		if i > 0 { // the first delivery establishes the subscription
			latencies = append(latencies, elapsed)
		}
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	for _, pct := range []int{50, 95, 99} {
		rank := int(math.Ceil(float64(n*pct) / 100))
		fmt.Printf("p%d %s\n", pct, latencies[rank-1].Round(time.Microsecond))
	}
	return nil
}
