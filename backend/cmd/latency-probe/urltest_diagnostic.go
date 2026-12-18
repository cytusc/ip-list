package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/netip"
	"os"
	"strings"
	"time"

	"ipguard/backend/internal/ipguard"
)

func runURLTestDiagnostic(args []string, input io.Reader, output io.Writer) error {
	flags := flag.NewFlagSet("diagnose-urltest", flag.ContinueOnError)
	file := flags.String("node-file", "-", "one node share link; use - to read it privately from stdin")
	ipArg := flags.String("ip", "", "one explicitly selected candidate IPv4")
	iface := flags.String("interface", "", "physical outbound interface")
	engine := flags.String("core", "sing-box", "sing-box or explicitly select xray for VLESS gRPC")
	target := flags.String("target", "gstatic", "gstatic or google HTTP 204 endpoint")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	ip, err := netip.ParseAddr(*ipArg)
	if err != nil || !ip.Is4() || flags.NArg() != 0 {
		return errors.New("diagnostic requires one IPv4 via -ip")
	}
	targetURL, exists := map[string]string{
		"gstatic": "https://www.gstatic.com/generate_204",
		"google":  "https://www.google.com/generate_204",
	}[*target]
	if !exists || (*engine != "sing-box" && *engine != "xray") {
		return errors.New("invalid diagnostic core or target")
	}
	if *file != "-" {
		f, err := os.Open(*file)
		if err != nil {
			return errors.New("cannot open diagnostic node file")
		}
		defer f.Close()
		input = f
	}
	raw, err := io.ReadAll(io.LimitReader(input, 8193))
	if err != nil || len(raw) > 8192 {
		return errors.New("invalid diagnostic node input")
	}
	link := strings.TrimSpace(strings.TrimPrefix(string(raw), "\ufeff"))
	newProbe := ipguard.NewURLTestProbe
	if *engine == "xray" {
		newProbe = ipguard.NewXrayGRPCDiagnostic
	}
	result := struct {
		IP          string `json:"ip"`
		Engine      string `json:"measurement_engine"`
		Target      string `json:"target"`
		FailureKind string `json:"failure_kind,omitempty"`
		ipguard.ProxyLatency
	}{IP: ip.String(), Engine: *engine, Target: targetURL}
	factory, err := newProbe(link, *iface)
	if err != nil {
		switch {
		case errors.Is(err, ipguard.ErrGRPCMultiRequiresXray):
			result.FailureKind = "unsupported_core_transport"
		case errors.Is(err, ipguard.ErrDiagnosticInterface):
			result.FailureKind = "invalid_interface"
		default:
			result.FailureKind = "invalid_node_config"
		}
		return json.NewEncoder(output).Encode(result)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	tr, closeProbe, err := factory(ctx, ip)
	if err != nil {
		result.FailureKind = "core_start_failed"
	} else {
		defer closeProbe()
		result.ProxyLatency, err = ipguard.MeasureProxyLatencyDetails(ctx, tr, targetURL)
		result.FailureKind = ipguard.ProbeFailureKind(err)
	}
	// Diagnostics must never enter production speed archives or affect
	// candidate eligibility, even if the explicit Xray recheck succeeds.
	return json.NewEncoder(output).Encode(result)
}
