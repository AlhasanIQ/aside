// Measure an actual Aside publication from process launch to a warm watch reader.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

func main() {
	n := flag.Int("n", 100, "number of 256-byte posts")
	flag.Parse()
	if *n < 2 || *n > 499 {
		fmt.Fprintln(os.Stderr, "-n must be between 2 and 499")
		os.Exit(2)
	}
	if err := measure(*n); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func measure(n int) error {
	root, err := os.MkdirTemp("", "aside-bench-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	command := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "aside", args...)
		cmd.Env = append(os.Environ(), "ASIDE_HOME="+root, "ASIDE_ROOM=", "T3CODE_THREAD_ID=benchmark")
		cmd.Stderr = os.Stderr
		return cmd
	}
	raw, err := command("--json", "open", "--limit", strconv.Itoa(n+1), "measure publication").Output()
	if err != nil {
		return err
	}
	var room struct{ Room string }
	if err := json.Unmarshal(raw, &room); err != nil {
		return err
	}
	watch := command("--json", "--room", room.Room, "watch", "--after", "1")
	stdout, err := watch.StdoutPipe()
	if err != nil {
		return err
	}
	if err := watch.Start(); err != nil {
		return err
	}
	defer func() { cancel(); watch.Wait() }()
	reader := json.NewDecoder(stdout)
	latencies := make([]time.Duration, 0, n)
	for i := 0; i <= n; i++ {
		body := fmt.Sprintf("%04d", i) + strings.Repeat("x", 252)
		send := command("--room", room.Room, "say", body)
		send.Stdout = io.Discard
		start := time.Now()
		if err := send.Start(); err != nil {
			return err
		}
		var event struct {
			Seq  int
			Text string
		}
		err := reader.Decode(&event)
		elapsed := time.Since(start)
		if sendErr := send.Wait(); sendErr != nil {
			return sendErr
		}
		if err != nil {
			return err
		}
		if event.Seq != i+2 || event.Text != body {
			return fmt.Errorf("unexpected publication %d", event.Seq)
		}
		if i > 0 { // The first delivery establishes the subscription.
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
