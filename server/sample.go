package main

import (
	"context"
	"crypto/tls"
	"log"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

type sample struct {
	container string
	memoryMB  float64
	memoryPct float64
	cpuPct    float64
	pids      int
}

func sampleMachine(match string) []sample {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stats, err := exec.CommandContext(ctx, "docker", "stats", "--no-stream", "--format",
		"{{.Name}}\t{{.MemUsage}}\t{{.MemPerc}}\t{{.CPUPerc}}\t{{.PIDs}}").Output()
	if err != nil {
		if ctx.Err() != nil {
			log.Printf("ammit: the container client did not answer in 10s; no reading this tick")
		}
		return nil
	}
	statsLines := strings.Split(strings.TrimSpace(string(stats)), "\n")
	taken := make([]sample, 0, len(statsLines))
	for _, statsLine := range statsLines {
		cols := strings.Split(statsLine, "\t")
		if len(cols) < 5 {
			continue
		}
		container := strings.TrimSpace(cols[0])
		if match != "" && !strings.Contains(container, match) {
			continue
		}
		used, _, _ := strings.Cut(cols[1], "/")
		pids, _ := strconv.Atoi(strings.TrimSpace(cols[4]))
		taken = append(taken, sample{
			container: container,
			memoryMB:  megabytes(used),
			memoryPct: percent(cols[2]),
			cpuPct:    percent(cols[3]),
			pids:      pids,
		})
	}
	return taken
}

func megabytes(text string) float64 {
	text = strings.TrimSpace(text)
	cut := strings.IndexFunc(text, func(r rune) bool {
		return r != '.' && (r < '0' || r > '9')
	})
	if cut <= 0 {
		return 0
	}
	number, err := strconv.ParseFloat(text[:cut], 64)
	if err != nil {
		return 0
	}
	switch strings.ToLower(strings.TrimSpace(text[cut:])) {
	case "b":
		return number / (1024 * 1024)
	case "kb", "kib":
		return number / 1024
	case "mb", "mib":
		return number
	case "gb", "gib":
		return number * 1024
	case "tb", "tib":
		return number * 1024 * 1024
	}
	return 0
}

func percent(text string) float64 {
	parsed, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(text), "%"), 64)
	if err != nil {
		return 0
	}
	return parsed
}

func netProbe(host string) (float64, bool) {
	dialer := net.Dialer{Timeout: 10 * time.Second}
	started := time.Now()
	tlsDialer := tls.Dialer{
		NetDialer: &dialer,
		Config: &tls.Config{
			ServerName: strings.Split(host, ":")[0],
			MinVersion: tls.VersionTLS12,
		},
	}
	conn, err := tlsDialer.DialContext(context.Background(), "tcp", host)
	elapsedMs := float64(time.Since(started).Microseconds()) / 1000
	if err != nil {
		return elapsedMs, false
	}
	if closed := conn.Close(); closed != nil {
		log.Printf("ammit: closing the probe connection failed: %v", closed)
	}
	return elapsedMs, true
}

var lastSample float64

func keepSamples(conf Config) error {
	every, ok := conf.num("sample", "every")
	if !ok {
		every = 60
	}
	if every <= 0 {
		return skipped("sample.every is not positive: sampling is off")
	}
	now := float64(time.Now().UnixNano()) / 1e9
	if now-lastSample < every {
		return skipped("sampled less than sample.every ago")
	}
	lastSample = now

	limit, hasLimit := conf.num("limits", "memory_mb")

	inRun := ""
	if open := openRuns(); len(open) == 1 {
		inRun = open[0].run
	}
	if host := conf.str("sample", "net_probe", "api.anthropic.com:443"); host != "" && host != "off" {
		latencyMs, reachable := netProbe(host)
		store(event{
			"kind": "netprobe", "at": now, "host": host,
			"latency_ms": latencyMs, "ok": reachable, "run": inRun,
		})
		if limit, has := conf.num("limits", "net_probe_ms"); has && limit > 0 &&
			(!reachable || latencyMs > limit) && !recently("limits.net_probe_ms", host, 300) {
			action := conf.str("actions", "on_net_probe", "warn")
			ctx := map[string]string{"host": host}
			for field, fieldValue := range conf["context"] {
				if _, taken := ctx[field]; !taken {
					ctx[field] = fieldValue
				}
			}
			judge("net", inRun, host, "limits.net_probe_ms", limit, latencyMs,
				action, act(action, conf, ctx))
		}
	}
	for _, machine := range sampleMachine(conf.str("sample", "containers", "")) {
		store(event{
			"kind": "sample", "at": now, "container": machine.container,
			"memory_mb": machine.memoryMB, "memory_pct": machine.memoryPct,
			"cpu_pct": machine.cpuPct, "pids": machine.pids, "run": inRun,
		})
		if !hasLimit || machine.memoryMB <= limit ||
			recently("limits.memory_mb", machine.container, 600) {
			continue
		}
		action := conf.str("actions", "on_memory", "warn")
		ctx := map[string]string{"container": machine.container, "worker": machine.container}
		for field, fieldValue := range conf["context"] {
			if _, taken := ctx[field]; !taken {
				ctx[field] = fieldValue
			}
		}
		judge("container", "", machine.container, "limits.memory_mb", limit, machine.memoryMB,
			action, act(action, conf, ctx))
	}
	return nil
}

func init() {
	if _, err := exec.LookPath("docker"); err != nil {
		log.Printf("ammit: no container client on PATH — memory and cpu will be empty")
	}
}
