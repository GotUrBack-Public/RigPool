package llama

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/GotUrBack-Public/RigPool/internal/proc"
)

const (
	defaultMarginMiB = 1024 // llama.cpp's own default per device
	fitTimeout       = 3 * time.Minute
)

// FitRequest describes the model and the memory that is really free.
type FitRequest struct {
	RPC      []string
	Only     []string // names of the devices to use, empty for llama.cpp's choice
	Model    string
	Ctx      int
	Parallel int
	Devices  []Device // as listed by Install.Devices, in that order
	// RealFreeMiB corrects llama.cpp's free memory by device name.
	RealFreeMiB map[string]uint64
	HostFreeMiB uint64
}

// Share is the memory one device has to provide.
type Share struct {
	Name     string `json:"name"`
	RPC      bool   `json:"rpc"`
	Host     bool   `json:"host"`
	ModelMiB uint64 `json:"model_mib"`
	NeedMiB  uint64 `json:"need_mib"`
	FreeMiB  uint64 `json:"free_mib"`
}

// Plan is a distribution that was checked against the free memory.
type Plan struct {
	Args   []string
	Shares []Share
}

// NotFitError lists every device that lacks memory.
type NotFitError struct{ Short []Share }

func (e *NotFitError) Error() string {
	return "das Modell passt nicht in den gemeinsamen Speicher: " + e.Numbers()
}

// Numbers says for each device what is needed and what is free.
func (e *NotFitError) Numbers() string {
	parts := make([]string, len(e.Short))
	for i, s := range e.Short {
		parts[i] = fmt.Sprintf("%s braucht %s, frei sind %s", s.Name, GiB(s.NeedMiB), GiB(s.FreeMiB))
	}
	return strings.Join(parts, "; ")
}

// GiB formats a MiB amount for people.
func GiB(mib uint64) string {
	return strings.Replace(fmt.Sprintf("%.1f GiB", float64(mib)/1024), ".", ",", 1)
}

// Fit lets llama.cpp plan the distribution without loading weights and then
// checks the result. The second step is needed because llama.cpp treats the
// main PC's RAM as unlimited and reports success even if it is not enough.
func (in Install) Fit(ctx context.Context, r FitRequest) (Plan, error) {
	ctx, cancel := context.WithTimeout(ctx, fitTimeout)
	defer cancel()
	base := append(deviceArgs(r.RPC, r.Only), "-m", r.Model, "-np", strconv.Itoa(r.Parallel), "--split-mode", "layer")

	args := append(append([]string{}, base...), "-c", strconv.Itoa(r.Ctx))
	if m := margins(r.Devices, r.RealFreeMiB); m != "" {
		args = append(args, "-fitt", m)
	}
	out, errOut, err := proc.Run(ctx, in.FitPath, args, Env())
	if err != nil {
		return Plan{}, fmt.Errorf("llama.cpp kann das Modell nicht planen: %s", reason(err, errOut))
	}
	planArgs, err := parsePlanArgs(out)
	if err != nil {
		return Plan{}, err
	}

	shares, err := in.breakdown(ctx, append(append([]string{}, base...), planArgs...))
	if err != nil {
		return Plan{}, err
	}
	var short []Share
	for i := range shares {
		s := &shares[i]
		if s.Host {
			s.FreeMiB = r.HostFreeMiB
		} else if free, ok := r.RealFreeMiB[s.Name]; ok {
			s.FreeMiB = min(s.FreeMiB, free)
		}
		if s.NeedMiB > s.FreeMiB {
			short = append(short, *s)
		}
	}
	if short != nil {
		return Plan{}, &NotFitError{Short: short}
	}
	return Plan{Args: planArgs, Shares: shares}, nil
}

func (in Install) breakdown(ctx context.Context, args []string) ([]Share, error) {
	out, errOut, err := proc.Run(ctx, in.FitPath, append(args, "-fitp", "on", "--log-jsonl"), Env())
	if err != nil {
		return nil, fmt.Errorf("llama.cpp kann den Speicherbedarf nicht berechnen: %s", reason(err, errOut))
	}
	return parseBreakdown(out)
}

// Need calculates the memory of a model that runs only on this PC, on one
// device or on the CPU if device is empty.
func (in Install) Need(ctx context.Context, model, device string, ctxSize, parallel int) (deviceMiB, hostMiB uint64, err error) {
	ctx, cancel := context.WithTimeout(ctx, fitTimeout)
	defer cancel()
	shares, err := in.breakdown(ctx, []string{"--device", deviceOrNone(device), "-ngl", "all", "-m", model,
		"-c", strconv.Itoa(ctxSize), "-np", strconv.Itoa(parallel)})
	for _, s := range shares {
		if s.Host {
			hostMiB += s.NeedMiB
		} else {
			deviceMiB += s.NeedMiB
		}
	}
	return deviceMiB, hostMiB, err
}

// margins raises the safety margin of devices whose free memory llama.cpp
// overestimates, so that it plans with the real value. llama.cpp expects them
// in the order of the model's devices, where rpc-servers always come first,
// while --list-devices shows them last.
func margins(devs []Device, real map[string]uint64) string {
	if len(devs) == 0 {
		return ""
	}
	devs = slices.Clone(devs)
	slices.SortStableFunc(devs, func(a, b Device) int { return cmp.Compare(rpcFirst(a.Name), rpcFirst(b.Name)) })
	parts := make([]string, len(devs))
	for i, d := range devs {
		m := uint64(defaultMarginMiB)
		if free, ok := real[d.Name]; ok && free < d.FreeMiB {
			m += d.FreeMiB - free
		}
		parts[i] = strconv.FormatUint(m, 10)
	}
	return strings.Join(parts, ",")
}

func isRPC(device string) bool { return strings.HasPrefix(device, "RPC") }

func rpcFirst(device string) int {
	if isRPC(device) {
		return 0
	}
	return 1
}

// parsePlanArgs reads the line llama-fit-params prints for use in a shell,
// for example: -c 4096 -ngl 30 -ts 20,10 -ot "blk\.1\..*=CPU"
func parsePlanArgs(out string) ([]string, error) {
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "-c ") {
			continue
		}
		var args []string
		for i, part := range strings.Split(line, `"`) {
			if i%2 == 1 {
				args = append(args, part) // inside quotes: one argument
			} else {
				args = append(args, strings.Fields(part)...)
			}
		}
		if strings.Count(line, `"`)%2 != 0 || len(args)%2 != 0 {
			break
		}
		return args, nil
	}
	return nil, errors.New("llama-fit-params hat keinen verwertbaren Plan ausgegeben")
}

func parseBreakdown(out string) ([]Share, error) {
	for _, line := range strings.Split(out, "\n") {
		var msg struct {
			Type string `json:"type"`
			Data struct {
				Unit string `json:"unit"`
				Rows []struct {
					Kind, Name, Description string
					Free, Self, Model       uint64
				} `json:"rows"`
			} `json:"data"`
		}
		if json.Unmarshal([]byte(line), &msg) != nil || msg.Type != "fit_memory_breakdown" {
			continue
		}
		if msg.Data.Unit != "MiB" || len(msg.Data.Rows) == 0 {
			break
		}
		var shares []Share
		var host *Share
		var extraNeed, extraModel uint64
		for _, r := range msg.Data.Rows {
			if r.Kind == "buffer_type" {
				// Weights the CPU keeps in another layout, for example
				// CPU_REPACK or AMX. They are in the same RAM as the host row.
				extraNeed += r.Self
				extraModel += r.Model
				continue
			}
			shares = append(shares, Share{
				Name: r.Name, RPC: isRPC(r.Name), Host: r.Kind == "host",
				ModelMiB: r.Model, NeedMiB: r.Self, FreeMiB: r.Free,
			})
		}
		for i := range shares {
			if shares[i].Host {
				host = &shares[i]
			}
		}
		if host == nil {
			break
		}
		host.NeedMiB += extraNeed
		host.ModelMiB += extraModel
		return shares, nil
	}
	return nil, errors.New("llama-fit-params hat keine Speicheraufstellung ausgegeben")
}
