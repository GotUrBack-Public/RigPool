package proc

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as the child process.
func TestMain(m *testing.M) {
	switch os.Getenv("PROC_TEST_ROLE") {
	case "":
		os.Exit(m.Run())
	case "talk":
		fmt.Println("eins")
		fmt.Fprintln(os.Stderr, "zwei")
		fmt.Print("ohne Zeilenende")
		os.Exit(3)
	case "sleep":
		fmt.Println("bereit")
		time.Sleep(time.Minute)
	case "parent":
		p, err := Start(os.Args[0], nil, append(os.Environ(), "PROC_TEST_ROLE=sleep"), nil)
		if err != nil {
			panic(err)
		}
		fmt.Println(p.pid)
		os.Stdin.Read(make([]byte, 1)) // until killed
	}
}

func role(r string) []string { return append(os.Environ(), "PROC_TEST_ROLE="+r) }

func TestOutputAndExitCode(t *testing.T) {
	var got []string
	p, err := Start(os.Args[0], nil, role("talk"), func(l string) { got = append(got, l) })
	if err != nil {
		t.Fatal(err)
	}
	<-p.Done()
	var ee *exec.ExitError
	if !errors.As(p.Err(), &ee) || ee.ExitCode() != 3 {
		t.Fatalf("exit: %v", p.Err())
	}
	for _, want := range []string{"eins", "zwei", "ohne Zeilenende"} {
		if !slices.Contains(got, want) || !slices.Contains(p.LastLines(), want) {
			t.Errorf("line %q missing in %q", want, got)
		}
	}
}

func TestStopEndsProcess(t *testing.T) {
	ready := make(chan struct{})
	p, err := Start(os.Args[0], nil, role("sleep"), func(string) { close(ready) })
	if err != nil {
		t.Fatal(err)
	}
	<-ready
	if !p.Alive() {
		t.Fatal("not alive")
	}
	start := time.Now()
	p.Stop()
	p.Stop() // must be safe twice
	if p.Alive() || time.Since(start) > 5*time.Second {
		t.Fatal("Stop did not end the process promptly")
	}
}

func TestRunHonoursTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err := Run(ctx, os.Args[0], nil, role("sleep"))
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 5*time.Second {
		t.Fatalf("err %v after %v", err, time.Since(start))
	}
}

func TestRunSeparatesStreams(t *testing.T) {
	out, errOut, err := Run(context.Background(), os.Args[0], nil, role("talk"))
	if err == nil || !strings.HasPrefix(out, "eins") || strings.TrimSpace(errOut) != "zwei" {
		t.Fatalf("%q %q %v", out, errOut, err)
	}
}

func TestMissingProgram(t *testing.T) {
	if _, err := Start("gibt-es-nicht", nil, nil, nil); err == nil {
		t.Error("Start accepted a missing program")
	}
	if _, _, err := Run(context.Background(), "gibt-es-nicht", nil, nil); err == nil {
		t.Error("Run accepted a missing program")
	}
}

// If RigPool itself is killed, no llama.cpp process may keep the GPU occupied.
func TestChildDiesWithParent(t *testing.T) {
	cmd := exec.Command(os.Args[0])
	cmd.Env = role("parent")
	in, _ := cmd.StdinPipe()
	defer in.Close()
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	fmt.Sscan(line, &pid)
	if pid == 0 || !pidAlive(pid) {
		t.Fatalf("grandchild %d is not running", pid)
	}
	cmd.Process.Kill()
	cmd.Wait()
	for deadline := time.Now().Add(5 * time.Second); pidAlive(pid); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("grandchild survived its parent")
		}
	}
}

func TestCleanEnv(t *testing.T) {
	t.Setenv("LLAMA_ARG_HOST", "0.0.0.0")
	env := CleanEnv([]string{"LLAMA_ARG_"}, "X=1")
	if slices.Contains(env, "LLAMA_ARG_HOST=0.0.0.0") || !slices.Contains(env, "X=1") {
		t.Fatal("environment not cleaned")
	}
}
