"use strict";

/**
 * Doimus Native Plugin Runtime — host mode.
 *
 * This script is spawned as a child process by the Go plugin sandbox and serves
 * ONE OR MORE plugins from a single Node process. Plugins communicate directly
 * with Doimus using a minimal, type-free protocol.
 *
 * Communication with the Go host is via newline-delimited JSON on stdin/stdout.
 * Every message carries the plugin it belongs to in `plugin_id`, so one process
 * can host several independent plugins; the Go side routes accordingly.
 *
 * Go → Node:
 *   { "type": "start",            "plugin_id": "...", "package": "doimus-ring", "config": "<json-string>", "permissions": ["camera"] }
 *   { "type": "command",          "plugin_id": "...", "device_id": "uuid", "key": "on", "value": true }
 *   { "type": "set_config",       "plugin_id": "...", "config": "<json-string>" }
 *   { "type": "set_oauth_tokens", "plugin_id": "...", "tokens": { access_token, refresh_token, token_type, expires_at } }
 *   { "type": "device_event",     "plugin_id": "...", "device_id": "uuid", "source_plugin_id": "...", "device_name": "Living room lamp", "device_type": "light", "device_capabilities": ["on", "brightness"], "state": { "on": true } }
 *   { "type": "device_snapshot",  "plugin_id": "...", "devices": [ { id, name, type, room, plugin_id, state, capabilities, metadata }, ... ] }   // once after an accepted subscribe_events: the graph is complete from the plugin's first tick
 *   { "type": "stop",             "plugin_id": "..." }   // unload one plugin
 *   { "type": "stop" }                                    // unload everything
 *
 * Node → Go (all carry plugin_id, except "mem"):
 *   { "type": "mem",               "plugin_id": "",    "rss": 123, "heap_used": 456, "heap_total": 789 }
 *   { "type": "device_register",   "plugin_id": "...", "device": { id, name, type, state, capabilities } }
 *   { "type": "device_update",     "plugin_id": "...", "device_id": "uuid", "state": { "on": true } }
 *   { "type": "log",               "plugin_id": "...", "level": "info", "message": "..." }
 *   { "type": "error",             "plugin_id": "...", "message": "..." }
 *   { "type": "plugin_warning",    "plugin_id": "...", "code": "...", "message": "..." }
 *   { "type": "mjpeg_frame",       "plugin_id": "...", "device_id": "uuid", "camera_id": "main", "jpeg_path": "/tmp/.../frame.bin" }
 *   { "type": "image",             "plugin_id": "...", "device_id": "uuid", "image_key": "condition", "image_mime": "image/svg+xml", "image_path": "/tmp/.../image.bin" }
 *   { "type": "subscribe_events",  "plugin_id": "..." }
 *   { "type": "device_command",    "plugin_id": "...", "device_id": "uuid", "key": "color_temp", "value": 3000 }  (requires devices:write)
 *   { "type": "backup_request",    "plugin_id": "...", "request_id": "uuid", "mode": "safe", "passphrase": "" }  (requires backup)
 *   { "type": "backup_result",     "plugin_id": "...", "request_id": "uuid", "ok": true, "result": { path, filename, size, created_at, mode } }
 */

const readline = require("readline");
const crypto = require("crypto");
const fs = require("fs");
const path = require("path");

// Explicit umask: payload files are written for the hub to read, and plugin
// state files should never inherit a more permissive mode from the host.
process.umask(0o022);

const INSTALL_DIR = process.argv[2] || "/tmp/doimus-plugins";
const TRANSFER_DIR = process.argv[3] || "";

let transferSeq = 0;

/**
 * pluginId -> {
 *   packageName, instance, config, permissions, oauthTokens,
 *   deviceEventHandler, commandHandler, actionHandler, snapshotHandler,
 *   pendingCommands
 * }
 */
const plugins = new Map();

function send(obj) {
  process.stdout.write(JSON.stringify(obj) + "\n");
}

// Report this process's memory so the hub can attribute footprint to the plugin
// it runs. The sample names no plugin (it is per-process), so the Go host
// records it rather than routing it. unref() so the timer never keeps the
// process alive by itself.
setInterval(() => {
  const m = process.memoryUsage();
  send({
    type: "mem",
    plugin_id: "",
    rss: m.rss,
    heap_used: m.heapUsed,
    heap_total: m.heapTotal,
  });
}, 30000).unref();

function toBuffer(payload) {
  if (Buffer.isBuffer(payload)) return payload;
  if (payload instanceof ArrayBuffer) return Buffer.from(payload);
  if (ArrayBuffer.isView(payload)) {
    return Buffer.from(payload.buffer, payload.byteOffset, payload.byteLength);
  }
  return null;
}

function writePayload(pluginId, prefix, payload) {
  const buf = toBuffer(payload);
  if (!buf || !TRANSFER_DIR) return null;
  const filePath = path.join(
    TRANSFER_DIR,
    `${pluginId}-${prefix}-${process.pid}-${transferSeq++}.bin`,
  );
  try {
    fs.writeFileSync(filePath, buf, { mode: 0o644 });
    return filePath;
  } catch (_) {
    return null;
  }
}

function pluginPath(packageName) {
  return path.join(INSTALL_DIR, packageName);
}

function logFn(pluginId, level, message) {
  send({ type: "log", plugin_id: pluginId, level, message: String(message) });
}

// api.log is both callable (api.log("info", "msg")) and an object with named
// level methods (api.log.debug("msg")) so plugins using either convention work.
function makeLogger(pluginId) {
  const fn = (level, message) => logFn(pluginId, level, message);
  const fmt = (...args) => args.map(String).join(" ");
  fn.debug = (...a) => fn("debug", fmt(...a));
  fn.info = (...a) => fn("info", fmt(...a));
  fn.warn = (...a) => fn("warn", fmt(...a));
  fn.error = (...a) => fn("error", fmt(...a));
  fn.log = (...a) => fn("info", fmt(...a));
  return fn;
}

// A plugin that declared no permissions is a legacy/unrestricted plugin; a
// non-empty list restricts it to exactly those capabilities.
function hasPermission(state, permission) {
  if (state.permissions === null) return true;
  return state.permissions.includes(permission);
}

function denyPermission(pluginId, method, permission) {
  logFn(
    pluginId,
    "warn",
    `api.${method} denied: plugin did not declare the "${permission}" permission`,
  );
  send({
    type: "plugin_warning",
    plugin_id: pluginId,
    code: "permission_denied",
    message: `Plugin attempted to use the "${permission}" capability without declaring it in package.json.`,
  });
}

// requirePermission reports whether the plugin declared `permission`. When it did
// not, the denial is reported once and the caller must bail out.
function requirePermission(pluginId, method, permission) {
  const st = plugins.get(pluginId);
  if (st && hasPermission(st, permission)) return true;
  denyPermission(pluginId, method, permission);
  return false;
}

// handlerDisposer returns a function that clears `field` on the plugin's state
// if it still holds `handler`. Handlers are single-slot setters, so a plugin
// that re-registers on every start() (e.g. after setConfig) would otherwise
// accumulate closures that all fire. Plugins that ignore the return value are
// unaffected.
function handlerDisposer(pluginId, field, handler) {
  return () => {
    const st = plugins.get(pluginId);
    if (st && st[field] === handler) st[field] = null;
  };
}

function makeApi(pluginId) {
  const state = () => plugins.get(pluginId);
  const log = makeLogger(pluginId);

  return {
    registerDevice(device) {
      send({ type: "device_register", plugin_id: pluginId, device });
    },

    updateDeviceState(deviceId, deviceState) {
      send({
        type: "device_update",
        plugin_id: pluginId,
        device_id: deviceId,
        state: deviceState,
      });
    },

    sendMjpegFrame(deviceId, cameraId, jpegPayload) {
      if (!requirePermission(pluginId, "sendMjpegFrame", "camera")) return;
      const filePath = writePayload(pluginId, "mjpeg", jpegPayload);
      if (!filePath) {
        const payloadType =
          jpegPayload === null
            ? "null"
            : jpegPayload === undefined
              ? "undefined"
              : typeof jpegPayload;
        log(
          "warn",
          "mjpeg_frame dropped: device=" +
            deviceId +
            " type=" +
            payloadType +
            " transferDir=" +
            (TRANSFER_DIR || "<unset>"),
        );
        return;
      }
      send({
        type: "mjpeg_frame",
        plugin_id: pluginId,
        device_id: deviceId,
        camera_id: cameraId,
        jpeg_path: filePath,
      });
    },

    updateDeviceImage(deviceId, key, imagePayload, mime) {
      if (!requirePermission(pluginId, "updateDeviceImage", "camera")) return;
      const filePath = writePayload(pluginId, "image", imagePayload);
      if (!filePath) {
        return; // TRANSFER_DIR unavailable or non-buffer payload — drop image
      }
      send({
        type: "image",
        plugin_id: pluginId,
        device_id: deviceId,
        image_key: key,
        image_path: filePath,
        image_mime: mime,
      });
    },

    subscribeDeviceEvents() {
      send({ type: "subscribe_events", plugin_id: pluginId });
    },

    /**
     * Command a foreign device (requires devices:write). The hub mirrors the
     * value and forwards the actuation to the owning plugin; watch
     * onDeviceEvent for the confirmed result.
     */
    setDeviceValue(deviceId, key, value) {
      if (!deviceId || !key) return;
      if (!requirePermission(pluginId, "setDeviceValue", "devices:write")) return;
      send({
        type: "device_command",
        plugin_id: pluginId,
        device_id: deviceId,
        key,
        value,
      });
    },

    /**
     * Receive the full device graph, delivered once after an accepted
     * subscribeDeviceEvents(): (devices) => {}. Register before subscribing
     * when the snapshot matters; keep it current with onDeviceEvent.
     */
    onDeviceSnapshot(handler) {
      const st = state();
      if (!st) return undefined;
      st.snapshotHandler = handler;
      return handlerDisposer(pluginId, "snapshotHandler", handler);
    },

    sendWebrtcSignaling(deviceId, data) {
      if (!requirePermission(pluginId, "sendWebrtcSignaling", "camera")) return;
      send({
        type: "webrtc_signaling",
        plugin_id: pluginId,
        device_id: deviceId,
        webrtc_signaling: data,
      });
    },

    // Report a structured health/config warning to the host (e.g. missing vendor
    // API permissions). code is a stable machine identifier, message is
    // user-facing. The host persists it and surfaces it in the mobile app.
    reportWarning(code, message) {
      send({
        type: "plugin_warning",
        plugin_id: pluginId,
        code,
        message: String(message || ""),
      });
    },

    onDeviceEvent(handler) {
      const st = state();
      if (!st) return undefined;
      st.deviceEventHandler = handler;
      return handlerDisposer(pluginId, "deviceEventHandler", handler);
    },

    onCommand(handler) {
      const st = state();
      if (!st) return undefined;
      st.commandHandler = handler;
      // Flush any commands that were buffered while the plugin was still
      // initialising and had not registered its commandHandler yet.
      if (st.pendingCommands.length > 0) {
        const batch = st.pendingCommands.slice();
        st.pendingCommands = [];
        for (const cmd of batch) {
          log(
            "debug",
            `runner: flushing buffered webrtc_command device_id=${cmd.device_id}`,
          );
          Promise.resolve()
            .then(() => handler(cmd.device_id, "webrtc", cmd.webrtc_signaling))
            .catch((e) => {
              send({
                type: "error",
                plugin_id: pluginId,
                message: `WebRTC buffered command error: ${e}`,
              });
            });
        }
      }
      return handlerDisposer(pluginId, "commandHandler", handler);
    },

    /**
     * Register the handler for hub actions: `{type:"action", action, params}`.
     * Its return value is sent back as the action result; a thrown error is
     * reported as a failure. Actions are the escape hatch for plugin-specific
     * flows that are not device commands (e.g. an account link).
     */
    onAction(handler) {
      const st = state();
      if (!st) return undefined;
      st.actionHandler = handler;
      return handlerDisposer(pluginId, "actionHandler", handler);
    },

    getConfig() {
      const st = state();
      return st ? st.config : {};
    },

    // Ask the hub to build a hub backup archive into this plugin's own data
    // directory. The hub writes the file (it never travels through the JSON
    // pipe) and resolves with { path, filename, size, created_at, mode }.
    requestBackup(options = {}) {
      if (!requirePermission(pluginId, "requestBackup", "backup")) {
        return Promise.reject(new Error('api.requestBackup requires the "backup" permission'));
      }
      const st = state();
      if (!st) return Promise.reject(new Error("plugin is not running"));
      const requestId = crypto.randomUUID();
      return new Promise((resolve, reject) => {
        st.pendingBackups.set(requestId, { resolve, reject });
        send({
          type: "backup_request",
          plugin_id: pluginId,
          request_id: requestId,
          mode: options.mode || "safe",
          passphrase: options.passphrase || "",
        });
      });
    },

    getOAuthToken(providerKey) {
      const st = state();
      if (!st || !st.oauthTokens) return null;
      if (providerKey !== undefined && providerKey !== null && providerKey !== "") {
        return st.oauthTokens[providerKey] || null;
      }
      if (st.oauthTokens[""]) return st.oauthTokens[""];
      const keys = Object.keys(st.oauthTokens);
      return keys.length === 1 ? st.oauthTokens[keys[0]] : null;
    },

    log,
  };
}

process.on("uncaughtException", (err) => {
  send({ type: "error", message: `Uncaught: ${err.stack || err}` });
  process.exit(1);
});
process.on("unhandledRejection", (reason) => {
  send({ type: "error", message: `Unhandled rejection: ${reason}` });
});

/** Remove a plugin's own modules from the require cache so a later start()
 *  re-reads the code from disk (needed after an update/rollback). */
function evictPluginCache(packageName) {
  const dir = path.resolve(pluginPath(packageName));
  for (const key of Object.keys(require.cache)) {
    if (key === dir || key.startsWith(dir + path.sep)) {
      delete require.cache[key];
    }
  }
}

// loadPlugin returns false when the plugin could not be loaded, so the caller
// does not report a plugin as started when it never was.
function loadPlugin(pluginId, packageName) {
  const st = plugins.get(pluginId);
  if (!st) return false;
  try {
    const mod = require(pluginPath(packageName));
    const instance = typeof mod === "function" ? mod : mod.default || mod;
    if (typeof instance.start !== "function") {
      send({
        type: "error",
        plugin_id: pluginId,
        message: `Plugin ${packageName} does not export a start() function`,
      });
      return false;
    }
    st.instance = instance;
    instance.start(st.config, makeApi(pluginId));
    return true;
  } catch (e) {
    send({
      type: "error",
      plugin_id: pluginId,
      message: `Failed to load plugin ${packageName}: ${e}`,
    });
    return false;
  }
}

function unloadPlugin(pluginId) {
  const st = plugins.get(pluginId);
  if (!st) return;
  try {
    if (st.instance && typeof st.instance.stop === "function") {
      st.instance.stop();
    }
  } catch (_) {}
  if (st.pendingBackups && st.pendingBackups.size > 0) {
    for (const pending of st.pendingBackups.values()) {
      pending.reject(new Error("plugin stopped"));
    }
    st.pendingBackups.clear();
  }
  evictPluginCache(st.packageName);
  plugins.delete(pluginId);
}

const rl = readline.createInterface({ input: process.stdin, terminal: false });

rl.on("line", (line) => {
  if (!line.trim()) return;
  let msg;
  try {
    msg = JSON.parse(line);
  } catch (_) {
    return;
  }

  // `stop` with no plugin_id unloads the whole host.
  if (msg.type === "stop") {
    if (msg.plugin_id) {
      unloadPlugin(msg.plugin_id);
      return;
    }
    for (const pluginId of Array.from(plugins.keys())) unloadPlugin(pluginId);
    process.exit(0);
    return;
  }

  const pluginId = msg.plugin_id;
  if (!pluginId) {
    logFn("", "warn", `runner: ${msg.type} message without plugin_id, ignored`);
    return;
  }

  switch (msg.type) {
    case "start": {
      let config = {};
      try {
        config = JSON.parse(msg.config || "{}");
      } catch (_) {
        config = {};
      }
      const packageName = msg.package || "";
      const existing = plugins.get(pluginId);
      if (existing) unloadPlugin(pluginId);
      plugins.set(pluginId, {
        packageName,
        instance: null,
        config,
        permissions:
          Array.isArray(msg.permissions) && msg.permissions.length > 0
            ? msg.permissions
            : null,
        oauthTokens: {},
        pendingBackups: new Map(),
        deviceEventHandler: null,
        commandHandler: null,
        actionHandler: null,
        snapshotHandler: null,
        pendingCommands: [],
      });
      const loaded = loadPlugin(pluginId, packageName);
      if (loaded) {
        logFn(pluginId, "info", `Plugin ${packageName} started`);
      }
      // The hub waits for this before reporting the plugin as running, so a
      // plugin whose start() blocks (or fails to load) surfaces as a startup
      // error instead of a silently wedged "running" plugin.
      send({ type: "started", plugin_id: pluginId, ok: loaded });
      break;
    }

    case "action": {
      const st = plugins.get(pluginId);
      const reply = (ok, payload) =>
        send({
          type: "action_result",
          plugin_id: pluginId,
          action_id: msg.action_id,
          ok,
          ...payload,
        });
      if (!st || typeof st.actionHandler !== "function") {
        reply(false, { error: `plugin has no handler for action "${msg.action}"` });
        break;
      }
      // The handler may be async; report its value, or why it failed.
      Promise.resolve()
        .then(() => st.actionHandler(msg.action, msg.params || {}))
        .then((result) => reply(true, { result: result === undefined ? null : result }))
        .catch((e) => reply(false, { error: String((e && e.message) || e) }));
      break;
    }

    case "command": {
      const st = plugins.get(pluginId);
      const reply = (ok, error) =>
        send({
          type: "command_result",
          plugin_id: pluginId,
          command_id: msg.command_id,
          device_id: msg.device_id,
          key: msg.key,
          ok,
          error: error || undefined,
        });
      if (!st || typeof st.commandHandler !== "function" || !msg.device_id) {
        reply(
          false,
          !st
            ? "plugin is not running"
            : !msg.device_id
              ? "missing device_id"
              : "plugin has no command handler",
        );
        break;
      }
      // commandHandler may be async — acknowledge success or report the error
      // so the hub can distinguish "sent" from "applied".
      Promise.resolve()
        .then(() => st.commandHandler(msg.device_id, msg.key, msg.value))
        .then(() => reply(true))
        .catch((e) => {
          reply(false, String((e && e.message) || e));
          send({
            type: "error",
            plugin_id: pluginId,
            message: `Command handler error: ${e}`,
          });
        });
      break;
    }

    case "set_oauth_tokens": {
      const st = plugins.get(pluginId);
      if (!st) break;
      if (!st.oauthTokens) st.oauthTokens = {};
      const key = msg.provider || "";
      if (msg.tokens) {
        st.oauthTokens[key] = msg.tokens;
      } else {
        delete st.oauthTokens[key];
      }
      break;
    }

    case "backup_result": {
      const st = plugins.get(pluginId);
      if (!st || !msg.request_id) break;
      const pending = st.pendingBackups.get(msg.request_id);
      if (!pending) break;
      st.pendingBackups.delete(msg.request_id);
      if (msg.ok) {
        pending.resolve(msg.result || {});
      } else {
        pending.reject(new Error(msg.error || "backup failed"));
      }
      break;
    }

    case "webrtc_command": {
      const st = plugins.get(pluginId);
      if (!st) break;
      if (!msg.device_id || !msg.webrtc_signaling) {
        logFn(
          pluginId,
          "warn",
          `runner: webrtc_command missing fields — device_id=${!!msg.device_id} hasSignaling=${!!msg.webrtc_signaling}`,
        );
        break;
      }
      if (!st.commandHandler) {
        // Plugin hasn't finished initialising yet — buffer the command so it's
        // replayed once the handler is registered.
        logFn(
          pluginId,
          "info",
          `runner: buffering webrtc_command device_id=${msg.device_id} (handler not ready)`,
        );
        st.pendingCommands.push({
          device_id: msg.device_id,
          webrtc_signaling: msg.webrtc_signaling,
        });
        break;
      }
      logFn(
        pluginId,
        "debug",
        `runner: webrtc_command received device_id=${msg.device_id} action=${msg.webrtc_signaling?.action || msg.webrtc_signaling?.event || "?"}`,
      );
      // commandHandler may be async — catch both sync and async errors.
      Promise.resolve()
        .then(() => st.commandHandler(msg.device_id, "webrtc", msg.webrtc_signaling))
        .catch((e) => {
          send({
            type: "error",
            plugin_id: pluginId,
            message: `WebRTC command error: ${e}`,
          });
        });
      break;
    }

    case "device_event": {
      const st = plugins.get(pluginId);
      if (st && st.deviceEventHandler && msg.device_id) {
        try {
          st.deviceEventHandler({
            deviceId: msg.device_id,
            sourcePluginId: msg.source_plugin_id,
            name: msg.device_name || "",
            type: msg.device_type || "",
            capabilities: msg.device_capabilities || [],
            state: msg.state || {},
          });
        } catch (e) {
          send({
            type: "error",
            plugin_id: pluginId,
            message: `Device event handler error: ${e}`,
          });
        }
      }
      break;
    }

    case "device_snapshot": {
      const st = plugins.get(pluginId);
      if (st && st.snapshotHandler) {
        try {
          st.snapshotHandler(Array.isArray(msg.devices) ? msg.devices : []);
        } catch (e) {
          send({
            type: "error",
            plugin_id: pluginId,
            message: `Device snapshot handler error: ${e}`,
          });
        }
      }
      break;
    }

    case "set_config": {
      const st = plugins.get(pluginId);
      if (!st) break;
      try {
        st.config = JSON.parse(msg.config || "{}");
      } catch (_) {
        st.config = {};
      }
      if (st.instance && typeof st.instance.setConfig === "function") {
        try {
          st.instance.setConfig(st.config);
        } catch (e) {
          send({
            type: "error",
            plugin_id: pluginId,
            message: `setConfig handler error: ${e}`,
          });
        }
      }
      break;
    }
  }
});
