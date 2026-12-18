package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"ipguard/backend/internal/ipguard"
)

const maxSubscriptionBytes = 2 << 20
const maxSubscriptionNodes = 200

type screenRow struct {
	Index int `json:"index"`
	ipguard.SubscriptionScreenResult
}

type screenReport struct {
	Engine    string      `json:"measurement_engine"`
	Target    string      `json:"target"`
	Total     int         `json:"total"`
	Succeeded int         `json:"succeeded"`
	Results   []screenRow `json:"results"`
}

func readSubscriptionNodes(input io.Reader) ([]string, error) {
	content, err := io.ReadAll(io.LimitReader(input, maxSubscriptionBytes+1))
	if err != nil || len(content) > maxSubscriptionBytes {
		return nil, errors.New("cannot read subscription or size exceeds 2 MiB")
	}
	body := strings.TrimSpace(strings.TrimPrefix(string(content), "\ufeff"))
	if !strings.Contains(body, "://") {
		encoded := strings.Join(strings.Fields(body), "")
		for _, dec := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
			if data, err := dec.DecodeString(encoded); err == nil {
				body = strings.TrimPrefix(string(data), "\ufeff")
				break
			}
		}
	}
	var nodes []string
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		scheme, _, hasScheme := strings.Cut(line, "://")
		if !hasScheme || len(scheme) == 0 || len(scheme) > 32 ||
			strings.ContainsAny(scheme, " /:<>\t") || scheme == "https" || scheme == "http" {
			return nil, errors.New("expected URI subscription contents, not a URL or an HTML page")
		}
		nodes = append(nodes, line)
		if len(nodes) > maxSubscriptionNodes {
			return nil, errors.New("subscription exceeds 200 nodes")
		}
	}
	if len(nodes) == 0 {
		return nil, errors.New("subscription contains no URI profiles")
	}
	return nodes, nil
}

func runSubscriptionScreen(ctx context.Context, args []string, input io.Reader, output io.Writer) error {
	flags := flag.NewFlagSet("screen-subscription", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	file := flags.String("file", "-", "URI subscription contents; use - to read privately from stdin")
	iface := flags.String("interface", "", "physical outbound interface")
	workers := flags.Int("workers", 3, "parallel diagnostics (1-4)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			flags.SetOutput(output)
			flags.PrintDefaults()
			return nil
		}
		return errors.New("invalid screen-subscription arguments; use -h")
	}
	if flags.NArg() != 0 || *workers < 1 || *workers > 4 {
		return errors.New("screen-subscription accepts 1-4 workers and no positional arguments")
	}
	if *file != "-" {
		f, err := os.Open(*file)
		if err != nil {
			return errors.New("cannot open subscription input file")
		}
		defer f.Close()
		input = f
	}
	nodes, err := readSubscriptionNodes(input)
	if err != nil {
		return err
	}
	bin := os.Getenv("XRAY_BIN")
	if bin == "" {
		bin = "xray"
	}
	if _, err := exec.LookPath(bin); err != nil {
		return errors.New("Xray executable not found; set XRAY_BIN")
	}
	screen, err := ipguard.NewXraySubscriptionScreen(*iface)
	if err != nil {
		return err
	}
	report, err := executeSubscriptionScreen(ctx, nodes, *workers, screen)
	if err != nil {
		return err
	}
	return json.NewEncoder(output).Encode(report)
}

func executeSubscriptionScreen(ctx context.Context, nodes []string, workers int, screen func(context.Context, string, string) ipguard.SubscriptionScreenResult) (screenReport, error) {
	const target = "https://www.gstatic.com/generate_204"
	report := screenReport{Engine: "xray", Target: target, Total: len(nodes), Results: make([]screenRow, len(nodes))}
	var group sync.WaitGroup
	for worker := 0; worker < min(workers, len(nodes)); worker++ {
		group.Go(func() {
			for i := worker; i < len(nodes) && ctx.Err() == nil; i += workers {
				attempt, cancel := context.WithTimeout(ctx, 12*time.Second)
				value := screen(attempt, nodes[i], target)
				cancel()
				report.Results[i] = screenRow{Index: i + 1, SubscriptionScreenResult: value}
			}
		})
	}
	group.Wait()
	if err := ctx.Err(); err != nil {
		return screenReport{}, err
	}
	for _, r := range report.Results {
		if r.BestMS > 0 {
			report.Succeeded++
		}
	}
	return report, nil
}
