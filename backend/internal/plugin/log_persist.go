package plugin

import (
	"log/slog"
)

// pluginLogWriter persists plugin log lines off the sandbox's message path.
//
// OnLog runs on the goroutine that reads a plugin's stdout, so a synchronous
// SQLite insert there would put disk I/O on the plugin's own message path. The
// channel is bounded: when the writer falls behind (a chatty plugin, a slow SD
// card) lines are dropped and the drop is reported once, rather than blocking
// the plugin or growing without limit.
type pluginLogWriter struct {
	store interface {
		AddPluginLog(pluginID, level, message string) error
	}
	log     *slog.Logger
	queue   chan pluginLogLine
	dropped chan struct{}
}

type pluginLogLine struct {
	pluginID string
	level    string
	message  string
}

const (
	pluginLogQueueSize = 1024
	pluginLogDroppedCode = "plugin_log_dropped"
)

func newPluginLogWriter(store interface {
	AddPluginLog(pluginID, level, message string) error
}, log *slog.Logger) *pluginLogWriter {
	w := &pluginLogWriter{
		store:   store,
		log:     log,
		queue:   make(chan pluginLogLine, pluginLogQueueSize),
		dropped: make(chan struct{}, 1),
	}
	go w.run()
	return w
}

// enqueue never blocks: a full queue drops the line.
func (w *pluginLogWriter) enqueue(pluginID, level, message string) {
	select {
	case w.queue <- pluginLogLine{pluginID, level, message}:
	default:
		select {
		case w.dropped <- struct{}{}:
			w.log.Warn("plugin log persistence falling behind; dropping lines")
		default:
		}
	}
}

func (w *pluginLogWriter) run() {
	for line := range w.queue {
		if err := w.store.AddPluginLog(line.pluginID, line.level, line.message); err != nil {
			w.log.Debug("persist plugin log", "error", err, "plugin_id", line.pluginID)
		}
	}
}
