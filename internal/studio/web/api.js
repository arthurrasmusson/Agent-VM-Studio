// NOCA Studio REST + WebSocket + Native GTK/Looking Glass Bridge Client

const StudioAPI = (() => {
  async function req(method, path, body) {
    const opts = { method, headers: {} };
    if (body !== undefined) {
      opts.headers["Content-Type"] = "application/json";
      opts.body = JSON.stringify(body);
    }
    const resp = await fetch(path, opts);
    const data = await resp.json().catch(() => ({}));
    if (!resp.ok) {
      throw new Error(data.error || `HTTP ${resp.status}`);
    }
    return data;
  }

  function nativePost(msg) {
    try {
      if (window.webkit && window.webkit.messageHandlers && window.webkit.messageHandlers.nocaNative) {
        window.webkit.messageHandlers.nocaNative.postMessage(JSON.stringify(msg));
        return true;
      }
    } catch (_) {}
    return false;
  }

  return {
    isNative: () => Boolean(window.__NOCA_NATIVE__ || (window.webkit && window.webkit.messageHandlers && window.webkit.messageHandlers.nocaNative)),
    nativeEmbedLG: (vm, shm, spicePort, rect, exclusive = false) => nativePost({ action: "embed_lg", vm, shm, spice_port: spicePort, exclusive, ...rect }),
    nativeEmbedSpice: (vm, spicePort, rect) => nativePost({ action: "embed_spice", vm, spice_port: spicePort, ...rect }),
    nativeMoveLG: (vm, rect, visible = true) => nativePost({ action: "move_lg", vm, visible, ...rect }),
    nativeSyncLGBatch: (items) => nativePost({ action: "sync_lg_batch", items }),
    nativeStopLG: (vm) => nativePost({ action: "stop_lg", vm }),
    nativeStopAllLG: () => nativePost({ action: "stop_all_lg" }),
    nativeHideAllLG: () => nativePost({ action: "hide_all_lg" }),
    nativeShowAllLG: () => nativePost({ action: "show_all_lg" }),
    nativeSetFullscreen: (enabled) => nativePost({ action: "set_fullscreen", enabled: Boolean(enabled) }),

    overview: () => req("GET", "/api/overview"),
    listVMs: () => req("GET", "/api/vms"),
    listMedia: () => req("GET", "/api/media"),
    buildVM: (payload) => req("POST", "/api/vms/build", payload),
    spawnDisposable: (template, shares = []) => req("POST", "/api/vms/spawn", { template, shares }),
    startVM: (name) => req("POST", `/api/vms/${encodeURIComponent(name)}/start`),
    stopVM: (name, force = false) => req("POST", `/api/vms/${encodeURIComponent(name)}/stop${force ? "?force=1" : ""}`),
    restartVM: (name) => req("POST", `/api/vms/${encodeURIComponent(name)}/restart`),
    removeVM: (name) => req("POST", `/api/vms/${encodeURIComponent(name)}/rm`),
    sendInput: (name, payload) => req("POST", `/api/vms/${encodeURIComponent(name)}/input`, payload),
    viewer: (name, payload) => req("POST", `/api/vms/${encodeURIComponent(name)}/viewer`, payload),
    execGuest: (name, command, cwd = "") => req("POST", `/api/vms/${encodeURIComponent(name)}/exec`, { command, cwd }),
    listFiles: (name, path) => req("GET", `/api/vms/${encodeURIComponent(name)}/files?path=${encodeURIComponent(path || "/")}`),
    readFile: (name, path) => req("GET", `/api/vms/${encodeURIComponent(name)}/file?path=${encodeURIComponent(path)}`),
    writeFile: (name, path, content) => req("POST", `/api/vms/${encodeURIComponent(name)}/file`, { path, content }),
    listVMfiles: () => req("GET", "/api/vmfiles"),
    ensureVGSP: (host_driver = "nvidia") => req("POST", "/api/host/vgsp", { host_driver }),
    markTemplate: (vm, template) => req("POST", "/api/templates/mark", { vm, template }),
    cloneTemplate: (template, name, start = true) => req("POST", "/api/templates/clone", { template, name, start }),
    removeTemplate: (template, force = true) => req("POST", "/api/templates/rm", { template, force }),

    listSessions: () => req("GET", "/api/sessions"),
    createSession: (payload) => req("POST", "/api/sessions", payload),
    getSession: (id) => req("GET", `/api/sessions/${encodeURIComponent(id)}`),
    deleteSession: (id) => req("DELETE", `/api/sessions/${encodeURIComponent(id)}`),
    prompt: (sessionId, payload) => req("POST", `/api/sessions/${encodeURIComponent(sessionId || "new")}/prompt`, payload),
    pauseSession: (id, paused) => req("POST", `/api/sessions/${encodeURIComponent(id)}/pause`, { paused }),
    injectSession: (id, text) => req("POST", `/api/sessions/${encodeURIComponent(id)}/inject`, { text }),
    cancelSession: (id) => req("POST", `/api/sessions/${encodeURIComponent(id)}/cancel`),
    decideApproval: (id, approve) => req("POST", `/api/approvals/${encodeURIComponent(id)}`, { approve }),

    listSwarms: () => req("GET", "/api/swarms"),
    launchSwarm: (payload) => req("POST", "/api/swarms", payload),
    getSwarm: (id) => req("GET", `/api/swarms/${encodeURIComponent(id)}`),
    cancelSwarm: (id) => req("POST", `/api/swarms/${encodeURIComponent(id)}/cancel`),

    listModels: () => req("GET", "/api/models"),
    saveModel: (payload) => req("POST", "/api/models", payload),
    testModel: (model_id) => req("POST", "/api/models/test", { model_id }),
    deleteModel: (id) => req("DELETE", `/api/models/${encodeURIComponent(id)}`),

    connectWS(onEvent, onStatus) {
      const proto = location.protocol === "https:" ? "wss:" : "ws:";
      const open = () => {
        const ws = new WebSocket(`${proto}//${location.host}/ws`);
        ws.onopen = () => onStatus && onStatus(true);
        ws.onmessage = (e) => { try { onEvent(JSON.parse(e.data)); } catch (_) {} };
        ws.onclose = () => { onStatus && onStatus(false); setTimeout(open, 1500); };
      };
      open();
    },
  };
})();
