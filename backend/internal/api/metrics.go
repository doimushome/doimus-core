package api

import (
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/doimus/backend/internal/automation"
	"github.com/doimus/backend/internal/plugin"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

// metricsHandlerFunc returns a Prometheus-compatible metrics handler.
func metricsHandlerFunc(reg *registry.Registry, engine *automation.Engine, mgr *plugin.Manager, start time.Time) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var memStats runtime.MemStats
		runtime.ReadMemStats(&memStats)

		var b strings.Builder

		// Uptime.
		uptime := time.Since(start).Seconds()
		b.WriteString("# HELP doimus_uptime_seconds Hub uptime in seconds.\n")
		b.WriteString("# TYPE doimus_uptime_seconds counter\n")
		b.WriteString("doimus_uptime_seconds " + strconv.FormatFloat(uptime, 'f', 0, 64) + "\n")

		// Memory.
		b.WriteString("# HELP doimus_memory_bytes Memory usage in bytes.\n")
		b.WriteString("# TYPE doimus_memory_bytes gauge\n")
		b.WriteString("doimus_memory_alloc_bytes " + strconv.FormatUint(memStats.Alloc, 10) + "\n")
		b.WriteString("doimus_memory_sys_bytes " + strconv.FormatUint(memStats.Sys, 10) + "\n")

		// Goroutines.
		b.WriteString("# HELP doimus_goroutines Number of goroutines.\n")
		b.WriteString("# TYPE doimus_goroutines gauge\n")
		b.WriteString("doimus_goroutines " + strconv.Itoa(runtime.NumGoroutine()) + "\n")

		// Devices.
		deviceCount := len(reg.GetAll())
		b.WriteString("# HELP doimus_devices_total Total number of registered devices.\n")
		b.WriteString("# TYPE doimus_devices_total gauge\n")
		b.WriteString("doimus_devices_total " + strconv.Itoa(deviceCount) + "\n")

		// Automations.
		if engine != nil {
			autoCount := engine.Len()
			b.WriteString("# HELP doimus_automations_total Total number of automation rules.\n")
			b.WriteString("# TYPE doimus_automations_total gauge\n")
			b.WriteString("doimus_automations_total " + strconv.Itoa(autoCount) + "\n")
		}

		// Plugins.
		if mgr != nil {
			plugins := mgr.GetAll()
			running := 0
			for _, p := range plugins {
				if p.Status == "running" {
					running++
				}
			}
			b.WriteString("# HELP doimus_plugins_total Total number of installed plugins.\n")
			b.WriteString("# TYPE doimus_plugins_total gauge\n")
			b.WriteString("doimus_plugins_total " + strconv.Itoa(len(plugins)) + "\n")
			b.WriteString("doimus_plugins_running " + strconv.Itoa(running) + "\n")
			b.WriteString("# HELP doimus_plugin_status Plugin status (1 for the current status).\n")
			b.WriteString("# TYPE doimus_plugin_status gauge\n")
			b.WriteString("# HELP doimus_plugin_restart_count Crash restarts of a plugin.\n")
			b.WriteString("# TYPE doimus_plugin_restart_count counter\n")
			b.WriteString("# HELP doimus_plugin_commands_failed_total Forwarded commands the plugin rejected, failed or did not acknowledge.\n")
			b.WriteString("# TYPE doimus_plugin_commands_failed_total counter\n")
			b.WriteString("# HELP doimus_plugin_cpu_percent CPU usage percent of a plugin's Node process (Linux).\n")
			b.WriteString("# TYPE doimus_plugin_cpu_percent gauge\n")
			for _, p := range plugins {
				label := escapeLabelValue(p.PackageName)
				status := escapeLabelValue(p.Status)
				b.WriteString("doimus_plugin_status{plugins=\"" + label + "\",status=\"" + status + "\"} 1\n")
				b.WriteString("doimus_plugin_restart_count{plugins=\"" + label + "\"} " + strconv.Itoa(p.RestartCount) + "\n")
				if sent, failed, _ := mgr.CommandStats(p.ID); sent > 0 {
					b.WriteString("doimus_plugin_commands_failed_total{plugins=\"" + label + "\"} " + strconv.FormatUint(failed, 10) + "\n")
				}
				if cpu, ok := mgr.PluginCPU(p.ID); ok {
					b.WriteString("doimus_plugin_cpu_percent{plugins=\"" + label + "\"} " + strconv.FormatFloat(cpu, 'f', 2, 64) + "\n")
				}
			}
		}

		// Per-plugin-process memory, as reported by each runner. One process runs
		// one plugin, so the `plugins` label names it: this is the signal that
		// attributes the fleet's footprint to specific plugins.
		if mgr != nil {
			samples := mgr.HostMemorySamples()
			if len(samples) > 0 {
				b.WriteString("# HELP doimus_plugin_process_rss_bytes Resident memory of a plugin Node process.\n")
				b.WriteString("# TYPE doimus_plugin_process_rss_bytes gauge\n")
				b.WriteString("# HELP doimus_plugin_process_heap_used_bytes V8 heap used by a plugin Node process.\n")
				b.WriteString("# TYPE doimus_plugin_process_heap_used_bytes gauge\n")
				b.WriteString("# HELP doimus_plugin_process_heap_total_bytes V8 heap total reserved by a plugin Node process.\n")
				b.WriteString("# TYPE doimus_plugin_process_heap_total_bytes gauge\n")
				b.WriteString("# HELP doimus_plugin_process_external_bytes Native/external memory used by a plugin Node process.\n")
				b.WriteString("# TYPE doimus_plugin_process_external_bytes gauge\n")
				b.WriteString("# HELP doimus_plugin_process_array_buffers_bytes ArrayBuffer memory used by a plugin Node process.\n")
				b.WriteString("# TYPE doimus_plugin_process_array_buffers_bytes gauge\n")
				for _, s := range samples {
					label := escapeLabelValue(s.Package)
					b.WriteString("doimus_plugin_process_rss_bytes{plugins=\"" + label + "\"} " + strconv.FormatUint(s.RSS, 10) + "\n")
					b.WriteString("doimus_plugin_process_heap_used_bytes{plugins=\"" + label + "\"} " + strconv.FormatUint(s.HeapUsed, 10) + "\n")
					b.WriteString("doimus_plugin_process_heap_total_bytes{plugins=\"" + label + "\"} " + strconv.FormatUint(s.HeapTotal, 10) + "\n")
					b.WriteString("doimus_plugin_process_external_bytes{plugins=\"" + label + "\"} " + strconv.FormatUint(s.External, 10) + "\n")
					b.WriteString("doimus_plugin_process_array_buffers_bytes{plugins=\"" + label + "\"} " + strconv.FormatUint(s.ArrayBuffers, 10) + "\n")
				}
			}
		}

		c.Set("Content-Type", "text/plain; version=0.0.4")
		return c.SendString(b.String())
	}
}

// escapeLabelValue escapes a Prometheus label value (backslash, double quote,
// newline).
func escapeLabelValue(v string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return r.Replace(v)
}
