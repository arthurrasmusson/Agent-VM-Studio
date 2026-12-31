// NOCA Studio — Adobe Spectrum Dark × VMware Workstation × Codex/OpenCode IDE

(() => {
  const SLASH_COMMANDS = [
    { cmd: "/swarm", desc: "Launch an AI swarm across existing, spawned, or auto-built VMs" },
    { cmd: "/build", desc: "Quick-build a Linux VM (/build linux-microvm my-vm)" },
    { cmd: "/screenshot", desc: "Capture lossless PNG screenshot of focused VM" },
    { cmd: "/exec", desc: "Run a shell command in focused VM via vmfe-guest" },
    { cmd: "/spawn", desc: "Spawn disposable VM(s) from a template (/spawn tpl 3)" },
    { cmd: "/lg", desc: "Embed native Looking Glass into the focused monitor" },
    { cmd: "/start", desc: "Start the focused VM" },
    { cmd: "/stop", desc: "Stop the focused VM" },
    { cmd: "/model", desc: "Open Models & API Providers" },
    { cmd: "/clear", desc: "Start a fresh AI session" },
  ];

  const STARTER_PROMPTS = [
    "Build and start a fast Ubuntu 24.04 VM named dev-1 and run a quick system check inside it",
    "List my local ISOs and templates, and walk me through installing a Windows VM with Looking Glass",
    "Launch a 2-VM coordinator swarm to benchmark CPU & disk performance and synthesize a report",
  ];

  const state = {
    overview: null,
    vms: [],
    templates: [],
    media: [],
    models: [],
    sessions: [],
    swarms: [],
    presets: [],
    selectedVMs: new Set(),
    focusedVM: "",
    layout: "focus",
    preFsLayout: "focus",
    preFsFps: 0,
    fullscreen: false,
    fsAIOpen: false,
    fpsMs: 0,
    kbCapture: false,
    mode: "computer-use",
    activeSessionId: "",
    messages: [],
    agentStatus: { running: false, paused: false, status: "idle", step: 0, detail: "" },
    activeSwarmId: "",
    embeddedLG: {},
    userStoppedLG: {},
    frameDims: {},
    frameURLs: {},
    frameBusy: {},
    termHistory: [],
    termHistIdx: -1,
    currentFilePath: "",
    acItems: [],
    acIndex: 0,
  };

  const $ = (id) => document.getElementById(id);

  function esc(str) {
    return String(str ?? "")
      .replace(/&/g, "&amp;")
      .replace(/</g, "&lt;")
      .replace(/>/g, "&gt;")
      .replace(/"/g, "&quot;");
  }

  function toast(msg, kind = "") {
    const el = document.createElement("div");
    el.className = "toast" + (kind ? " " + kind : "");
    el.textContent = msg;
    $("toast-root").appendChild(el);
    setTimeout(() => el.remove(), 3600);
  }

  function formatBytes(n) {
    if (!n || n <= 0) return "0 B";
    const units = ["B", "KB", "MB", "GB", "TB"];
    let i = 0;
    let v = n;
    while (v >= 1024 && i < units.length - 1) { v /= 1024; i++; }
    return `${v.toFixed(v >= 10 ? 0 : 1)} ${units[i]}`;
  }

  function renderMarkdown(text) {
    let s = esc(text || "");
    s = s.replace(/```([\w-]*)\n([\s\S]*?)```/g, (_, _l, c) => `<pre><code>${c}</code></pre>`);
    s = s.replace(/`([^`\n]+)`/g, "<code>$1</code>");
    s = s.replace(/\*\*([^*]+)\*\*/g, "<strong>$1</strong>");
    return s;
  }

  function localVMs() {
    return state.vms.filter((v) => v.provider === "libvirt");
  }

  function remoteVMs() {
    return state.vms.filter((v) => v.provider !== "libvirt");
  }

  function focusedVMObj() {
    return localVMs().find((v) => v.name === state.focusedVM) || null;
  }

  // ─── Native Looking Glass Bridge Callbacks ─────────────────────────────────

  window.__onNativeLGStatus = (info) => {
    if (!info || !info.vm) return;
    if (info.status === "embedded" || info.status === "fullscreen" || info.status === "spice_embedded") {
      state.embeddedLG[info.vm] = info.status;
    } else if (info.status === "stopped") {
      delete state.embeddedLG[info.vm];
    } else if (info.status === "error") {
      delete state.embeddedLG[info.vm];
      toast(`Looking Glass: ${info.detail}`, "err");
    }
    renderVMGrid();
    syncMonitorFooter();
    renderFullscreenVMSelect();
  };

  window.__onNativeFullscreen = (isFs) => {
    if (Boolean(isFs) !== Boolean(state.fullscreen)) {
      applyFullscreenState(Boolean(isFs), false);
    }
    setTimeout(syncEmbeddedLGRects, 60);
  };

  window.__onNativeResize = () => {
    requestAnimationFrame(syncEmbeddedLGRects);
  };

  function syncEmbeddedLGRects() {
    if (!StudioAPI.isNative()) return;
    const anyModal = Array.from(document.querySelectorAll(".modal")).some((m) => !m.classList.contains("hidden"));
    const anyMenu = Array.from(document.querySelectorAll(".menu-pop")).some((m) => !m.classList.contains("hidden"));
    if (anyModal || anyMenu) {
      StudioAPI.nativeHideAllLG();
      return;
    }
    const items = [];
    for (const vm of Object.keys(state.embeddedLG)) {
      const tile = document.querySelector(`.vm-tile[data-vm="${CSS.escape(vm)}"] [data-role="screen"]`);
      if (!tile) {
        items.push({ vm, x: 0, y: 0, width: 64, height: 64, visible: false });
        continue;
      }
      const r = tile.getBoundingClientRect();
      // In fullscreen, leave 40px top margin if AI overlay is open or HUD pinned; otherwise pure edge-to-edge!
      const topPad = state.fullscreen ? 42 : 0;
      const rightPad = (state.fullscreen && state.fsAIOpen) ? 436 : 0;
      items.push({
        vm,
        x: Math.round(r.left),
        y: Math.round(r.top + topPad),
        width: Math.max(64, Math.round(r.width - rightPad)),
        height: Math.max(64, Math.round(r.height - topPad)),
        visible: r.width > 40 && r.height > 40,
      });
    }
    if (items.length > 0) StudioAPI.nativeSyncLGBatch(items);
  }

  async function embedLookingGlass(vmName, exclusive = false) {
    delete state.userStoppedLG[vmName];
    const v = localVMs().find((x) => x.name === vmName);
    if (!v) return toast("Select a running local libvirt VM first", "err");
    if (v.state !== "running") return toast(`VM "${vmName}" is not running`, "err");

    if (v.kvmfr_ready && StudioAPI.isNative()) {
      const screen = document.querySelector(`.vm-tile[data-vm="${CSS.escape(vmName)}"] [data-role="screen"]`);
      const r = screen ? screen.getBoundingClientRect() : { left: 300, top: 80, width: 900, height: 540 };
      state.embeddedLG[vmName] = "starting";
      StudioAPI.nativeEmbedLG(vmName, `/dev/shm/${v.kvmfr_name}`, v.spice_port || 5900, {
        x: Math.round(r.left),
        y: Math.round(r.top),
        width: Math.round(r.width),
        height: Math.round(r.height),
      }, exclusive);
      return;
    }
    if (v.spice_port > 0 && StudioAPI.isNative() && !exclusive) {
      const screen = document.querySelector(`.vm-tile[data-vm="${CSS.escape(vmName)}"] [data-role="screen"]`);
      const r = screen ? screen.getBoundingClientRect() : { left: 300, top: 80, width: 900, height: 540 };
      state.embeddedLG[vmName] = "spice_embedded";
      StudioAPI.nativeEmbedSpice(vmName, v.spice_port, {
        x: Math.round(r.left),
        y: Math.round(r.top),
        width: Math.round(r.width),
        height: Math.round(r.height),
      });
      return;
    }
    toast(v.kvmfr_ready
      ? "Opening Looking Glass…"
      : "Live interactive QEMU framebuffer is streaming in the monitor (KVMFR Looking Glass activates on Looking Glass-enabled VMs)");
    try {
      const res = await StudioAPI.viewer(vmName, { action: "launch", prefer_lg: true, fullscreen: exclusive });
      toast(`Opened ${res.kind} viewer (PID ${res.pid})`, "ok");
    } catch (err) {
      toast("Viewer: " + err.message, "err");
    }
  }

  async function embedAllLookingGlass() {
    const vis = visibleVMs().filter((v) => v.state === "running");
    if (vis.length === 0) return toast("No running VMs visible", "err");
    let lgCount = 0;
    for (const v of vis) {
      if (v.kvmfr_ready && StudioAPI.isNative()) {
        await embedLookingGlass(v.name, false);
        lgCount++;
      }
    }
    if (lgCount > 0) {
      toast(`Embedded native Looking Glass across ${lgCount} VM(s)`, "ok");
    } else {
      toast(`Streaming live interactive QEMU frames across all ${vis.length} visible VM(s)`, "ok");
    }
  }

  function applyFullscreenState(enabled, tellNative = true) {
    state.fullscreen = enabled;
    const app = $("app");
    app.classList.toggle("vm-fullscreen", enabled);
    $("fs-hud").classList.toggle("hidden", !enabled);
    $("rail-fullscreen")?.classList.toggle("active", enabled);
    if (enabled) {
      state.preFsLayout = state.layout;
      state.preFsFps = state.fpsMs;
      state.layout = "focus";
      state.kbCapture = true;
      $("btn-fs-kb").textContent = "⌨ KB: ON";
      $("btn-fs-kb").classList.add("abtn-primary");
      renderFullscreenVMSelect();
      renderVMGrid();
      const v = focusedVMObj();
      if (v && v.state === "running" && StudioAPI.isNative() && !state.embeddedLG[v.name]) {
        setTimeout(() => embedLookingGlass(v.name, false), 120);
      }
    } else {
      state.fsAIOpen = false;
      app.classList.remove("fs-ai-open");
      state.layout = state.preFsLayout || "focus";
      state.fpsMs = state.preFsFps || 500;
      state.kbCapture = false;
      $("btn-mf-kb").textContent = "⌨ KB: Off";
      $("btn-mf-kb").classList.remove("abtn-primary");
      $("rail-kb").classList.remove("active");
      $("rail-pointer").classList.add("active");
      renderVMGrid();
      restartFrameLoop();
    }
    if (tellNative) {
      if (StudioAPI.isNative()) {
        StudioAPI.nativeSetFullscreen(enabled);
      } else if (enabled && document.documentElement.requestFullscreen) {
        document.documentElement.requestFullscreen().catch(() => {});
      } else if (!enabled && document.fullscreenElement) {
        document.exitFullscreen().catch(() => {});
      }
    }
    setTimeout(syncEmbeddedLGRects, 80);
  }

  function enterFullscreen(vmName) {
    if (vmName) state.focusedVM = vmName;
    if (!state.focusedVM && localVMs().length > 0) state.focusedVM = localVMs()[0].name;
    if (!state.focusedVM) return toast("Select or build a VM first to enter fullscreen", "err");
    applyFullscreenState(true, true);
  }

  function exitFullscreen() {
    applyFullscreenState(false, true);
  }

  function toggleFullscreenAI() {
    if (!state.fullscreen) return;
    state.fsAIOpen = !state.fsAIOpen;
    $("app").classList.toggle("fs-ai-open", state.fsAIOpen);
    $("btn-fs-ai").classList.toggle("abtn-primary", state.fsAIOpen);
    if (state.fsAIOpen) $("prompt-input").focus();
    setTimeout(syncEmbeddedLGRects, 40);
  }

  function renderFullscreenVMSelect() {
    const locals = localVMs();
    const sel = $("fs-vm-select");
    if (!sel) return;
    sel.innerHTML = locals.map((v) => `<option value="${esc(v.name)}">${esc(v.name)} (${esc(v.state)})</option>`).join("");
    if (state.focusedVM) sel.value = state.focusedVM;
    const v = focusedVMObj();
    if ($("fs-src-tag") && v) {
      $("fs-src-tag").textContent = state.embeddedLG[v.name] ? "Looking Glass" : (v.kvmfr_ready ? "LGMP" : "QEMU FB");
    }
  }

  // ─── Refresh Fleet & State ─────────────────────────────────────────────────

  async function refreshAll() {
    try {
      const [ov, sessRes, swRes, modRes] = await Promise.all([
        StudioAPI.overview(),
        StudioAPI.listSessions(),
        StudioAPI.listSwarms(),
        StudioAPI.listModels(),
      ]);
      state.overview = ov;
      state.vms = ov.vms || [];
      state.templates = ov.templates || [];
      state.media = ov.media || [];
      state.sessions = sessRes.sessions || [];
      state.swarms = swRes.swarms || [];
      state.models = modRes.models || [];

      syncSelection();
      renderAppbarChips();
      renderLibrary();
      renderVMTabs();
      renderVMGrid();
      syncMonitorFooter();
      renderDrawerVMSelect();
      renderSessionSelect();
      renderModelsSelect();
      renderFullscreenVMSelect();
      renderTargetChips();
      renderSwarmTemplates();
      if (state.activeSwarmId) {
        const sw = state.swarms.find((x) => x.id === state.activeSwarmId);
        if (sw) renderSwarmBoard(sw);
      }
      syncEmbeddedLGRects();
    } catch (err) {
      toast("Refresh failed: " + err.message, "err");
    }
  }

  function syncSelection() {
    const locals = localVMs();
    const names = new Set(locals.map((v) => v.name));
    for (const n of Array.from(state.selectedVMs)) {
      if (!names.has(n)) state.selectedVMs.delete(n);
    }
    if (state.focusedVM && !names.has(state.focusedVM)) state.focusedVM = "";
    if (!state.focusedVM && locals.length > 0) {
      const runningLG = locals.find((v) => v.state === "running" && v.kvmfr_ready);
      const running = locals.find((v) => v.state === "running");
      state.focusedVM = (runningLG || running || locals[0]).name;
    }
    if (state.selectedVMs.size === 0 && state.focusedVM) {
      state.selectedVMs.add(state.focusedVM);
    }
  }

  async function loadPresets() {
    try {
      const res = await StudioAPI.listVMfiles();
      state.presets = res.presets || [];
      $("preset-select").innerHTML = state.presets
        .map((p) => `<option value="${esc(p.name)}">VMfile.${esc(p.name)}</option>`)
        .join("");
      if (state.presets.length > 0 && !$("vmfile-editor").value) {
        $("vmfile-editor").value = state.presets[0].content;
      }
    } catch (_) {}
  }

  // ─── Top Bar & Status Bar ──────────────────────────────────────────────────

  function renderAppbarChips() {
    const ov = state.overview;
    if (!ov) return;
    const gpuLabels = (ov.gpus || []).map((g) => g.vendor_name || g.vendor).filter(Boolean);
    const uniqueGPUs = Array.from(new Set(gpuLabels));
    const mdevs = (ov.mdev_types || []).length;
    const gpuChip = $("chip-gpu");
    if (ov.vgsp_loaded) {
      gpuChip.textContent = `vGSP: ON (${mdevs} profiles)`;
      gpuChip.className = "chip chip-btn ok";
    } else if (ov.vgsp_installed) {
      gpuChip.textContent = `GPU: ${uniqueGPUs.join("+")} · Start vGSP`;
      gpuChip.className = "chip chip-btn warn";
    } else {
      gpuChip.textContent = `GPU: ${uniqueGPUs.join(" + ") || "CPU"}`;
      gpuChip.className = "chip chip-btn";
    }

    const lgChip = $("chip-lg");
    lgChip.textContent = ov.looking_glass_bin
      ? (StudioAPI.isNative() ? "LG: Native" : "LG: Ready")
      : "LG: SPICE";
    lgChip.className = "chip " + (ov.looking_glass_bin ? "ok" : "");

    const curModel = state.models.find((m) => m.id === $("model-select").value) || state.models.find((m) => m.is_default) || state.models[0];
    const mChip = $("chip-model");
    if (curModel) {
      mChip.textContent = `● ${curModel.model.split("/").pop()}`;
      if (!mChip.dataset.tested) {
        mChip.className = "chip chip-btn " + (curModel.source === "opencode-auth" ? "ok" : "");
      }
    }
    $("sb-engine").textContent = StudioAPI.isNative()
      ? "Native GTK + Looking Glass · Click VM to Capture (Right-Ctrl = Release) · Seamless SPICE"
      : "Web + Looking Glass";
  }

  function syncMonitorFooter() {
    const v = focusedVMObj();
    if (!v) {
      $("mf-source").textContent = "Standby";
      $("mf-dims").textContent = "No VM";
      $("sb-active-vm").textContent = "No local VM selected — prompt AI or click + New VM";
      return;
    }
    const dim = state.frameDims[v.name];
    const emb = state.embeddedLG[v.name];
    $("mf-source").textContent = emb === "spice_embedded"
      ? "SPICE · Full FPS"
      : (emb ? "LG · Full FPS" : (v.state === "running" ? "QEMU FB" : v.state));
    $("mf-dims").textContent = dim ? `${dim.w}×${dim.h}` : "";
    $("sb-active-vm").textContent = `${v.name} (${v.os} · ${v.state}${v.ip ? " · " + v.ip : ""}${v.agent_ready ? " · vmfe-guest" : ""})`;
  }

  // ─── Left Library Dock ─────────────────────────────────────────────────────

  function renderLibrary() {
    const locals = localVMs();
    const vmEl = $("vm-list");
    if (locals.length === 0) {
      vmEl.innerHTML = `<div class="mono-dim" style="padding:8px">No local VMs yet. Build one or ask the AI Agent →</div>`;
    } else {
      vmEl.innerHTML = locals.map((v) => {
        const checked = state.selectedVMs.has(v.name) ? "checked" : "";
        const active = v.name === state.focusedVM ? "active" : "";
        const pBtn = v.state === "running"
          ? `<button class="micro-btn" data-act="stop" data-vm="${esc(v.name)}" title="Stop">■</button>`
          : `<button class="micro-btn" data-act="start" data-vm="${esc(v.name)}" title="Start">▶</button>`;
        const lgBtn = v.state === "running"
          ? `<button class="micro-btn" data-act="lg" data-vm="${esc(v.name)}" title="Looking Glass">LG</button>`
          : "";
        return `<div class="list-row ${active}" data-vm="${esc(v.name)}">
          <div class="row-left">
            <input type="checkbox" class="vm-chk" data-vm="${esc(v.name)}" ${checked} />
            <span class="dot ${esc(v.state)}"></span>
            <div class="row-text">
              <div class="row-name">${esc(v.name)}</div>
              <div class="row-sub">${esc(v.os)}${v.ip ? " · " + esc(v.ip) : ""}${v.agent_ready ? " · agent" : ""}</div>
            </div>
          </div>
          <div class="row-acts">${lgBtn}${pBtn}</div>
        </div>`;
      }).join("");
    }

    $("tpl-count").textContent = String(state.templates.length);
    $("template-list").innerHTML = state.templates.length === 0
      ? `<div class="mono-dim" style="padding:6px 8px">No templates yet.</div>`
      : state.templates.map((t) => `<div class="list-row">
          <div class="row-left">
            <span class="tag">${esc(t.os)}</span>
            <div class="row-text"><div class="row-name">${esc(t.name)}</div></div>
          </div>
          <div class="row-acts">
            <button class="micro-btn" data-act="spawn" data-tpl="${esc(t.name)}" title="Spawn ephemeral disposable">Disp</button>
            <button class="micro-btn" data-act="clone" data-tpl="${esc(t.name)}" title="Clone persistent VM">Clone</button>
          </div>
        </div>`).join("");

    const remotes = remoteVMs();
    $("byovm-count").textContent = String(remotes.length);
    $("remote-group").classList.toggle("hidden", remotes.length === 0);
    $("byovm-list").innerHTML = remotes.map((v) => `<div class="list-row">
      <div class="row-left">
        <span class="dot"></span>
        <div class="row-text">
          <div class="row-name">${esc(v.name)}</div>
          <div class="row-sub">${esc(v.ip || "byovm")}${v.linked_sandbox ? " · " + esc(v.linked_sandbox) : ""}</div>
        </div>
      </div>
      <span class="tag">NOCA</span>
    </div>`).join("");

    // Media tab
    $("media-count").textContent = String(state.media.length);
    $("media-list").innerHTML = state.media.length === 0
      ? `<div class="mono-dim" style="padding:8px">No local .iso or .qcow2 files found in /var/lib/libvirt/images or ~/Downloads.</div>`
      : state.media.map((m) => `<div class="list-row">
          <div class="row-left">
            <span class="tag ${m.kind === "iso" ? "blue" : "green"}">${esc(m.kind.toUpperCase())}</span>
            <div class="row-text">
              <div class="row-name" title="${esc(m.path)}">${esc(m.name)}</div>
              <div class="row-sub">${formatBytes(m.size_bytes)}</div>
            </div>
          </div>
          <button class="micro-btn" data-use-media="${esc(m.path)}" data-media-kind="${esc(m.kind)}">Use</button>
        </div>`).join("");

    // History tab: Swarms + Sessions
    $("swarm-list").innerHTML = state.swarms.length === 0
      ? `<div class="mono-dim" style="padding:6px 8px">No swarm runs yet.</div>`
      : state.swarms.slice(0, 15).map((sw) => {
          const done = (sw.workers || []).filter((w) => w.status === "completed").length;
          const total = (sw.workers || []).length;
          return `<div class="list-row ${sw.id === state.activeSwarmId ? "active" : ""}" data-swarm="${esc(sw.id)}">
            <div class="row-left">
              <span class="dot ${esc(sw.status)}"></span>
              <div class="row-text"><div class="row-name">${esc(sw.title)}</div><div class="row-sub">${esc(sw.strategy)} · ${done}/${total}</div></div>
            </div>
          </div>`;
        }).join("");

    $("session-list").innerHTML = state.sessions.length === 0
      ? `<div class="mono-dim" style="padding:6px 8px">No saved sessions yet.</div>`
      : state.sessions.slice(0, 25).map((s) => `<div class="list-row ${s.id === state.activeSessionId ? "active" : ""}" data-sess="${esc(s.id)}">
          <div class="row-left">
            <span class="tag">${esc(s.mode === "computer-use" ? "AG" : s.mode.slice(0, 2).toUpperCase())}</span>
            <div class="row-text"><div class="row-name">${esc(s.title)}</div></div>
          </div>
          <button class="micro-btn" data-act="del-sess" data-sess="${esc(s.id)}">✕</button>
        </div>`).join("");
  }

  // ─── VMware-Style VM Tabs & Multi-VM Program Monitor ───────────────────────

  function renderVMTabs() {
    const locals = localVMs();
    const el = $("vm-tabs");
    el.innerHTML = locals.map((v) => `<button class="vmtab ${v.name === state.focusedVM ? "active" : ""}" data-vmtab="${esc(v.name)}">
      <span class="dot ${esc(v.state)}"></span>${esc(v.name)}
    </button>`).join("")
      + `<button class="vmtab" id="btn-vmtab-add" title="Build New VM">+ New VM</button>`;
  }

  function visibleVMs() {
    const locals = localVMs();
    const selected = locals.filter((v) => state.selectedVMs.has(v.name));
    if (state.layout === "focus" || state.fullscreen) {
      const f = locals.find((v) => v.name === state.focusedVM) || selected[0] || locals[0];
      return f ? [f] : [];
    }
    if (state.layout === "all") {
      return locals;
    }
    const cap = state.layout === "split" ? 2 : state.layout === "quad" ? 4 : 9;
    const pool = selected.length > 0 ? selected : locals;
    return pool.slice(0, cap);
  }

  function renderVMGrid() {
    const grid = $("vm-grid");
    const list = visibleVMs();
    const layoutClass = state.fullscreen ? "focus" : state.layout;
    grid.className = `vm-grid layout-${layoutClass}`;
    if (layoutClass === "all") {
      const cols = Math.max(1, Math.min(6, Math.ceil(Math.sqrt(Math.max(1, list.length)))));
      grid.style.setProperty("--wall-cols", String(cols));
    }

    if (list.length === 0) {
      grid.innerHTML = `<div class="welcome-stage">
        <div class="adobe-tile" style="width:44px;height:44px;font-size:20px;border-radius:10px">Ns</div>
        <h2 class="welcome-title">NOCA Studio</h2>
        <p class="welcome-sub">Build Linux &amp; Windows VMs, embed hardware-accelerated Looking Glass displays, and orchestrate arbitrarily large AI agent swarms alongside your own direct control.</p>
        <div class="welcome-cards">
          <button class="wcard" id="wc-ubuntu">
            <span class="wcard-title">▶ Quick Ubuntu 24.04 VM</span>
            <span class="wcard-desc">Build &amp; boot a fresh OVMF + TPM2 + vmfe-guest microVM in seconds.</span>
          </button>
          <button class="wcard" id="wc-windows">
            <span class="wcard-title">◫ Install Windows + Looking Glass</span>
            <span class="wcard-desc">Open VM Builder with unattended Windows 10/11 + Looking Glass B8 IDD.</span>
          </button>
          <button class="wcard" id="wc-swarm">
            <span class="wcard-title">⚡ Prompt AI to Build &amp; Swarm</span>
            <span class="wcard-desc">Let the Agent auto-build templates, size your swarm, and run tasks.</span>
          </button>
        </div>
      </div>`;
      $("wc-ubuntu")?.addEventListener("click", quickBuildUbuntu);
      $("wc-windows")?.addEventListener("click", () => openPresetBuilder("windows-desktop"));
      $("wc-swarm")?.addEventListener("click", openSwarmModal);
      return;
    }

    grid.querySelector(".welcome-stage")?.remove();
    const existing = new Map(Array.from(grid.querySelectorAll(".vm-tile")).map((el) => [el.dataset.vm, el]));
    const wanted = new Set(list.map((v) => v.name));
    for (const [n, el] of existing) {
      if (!wanted.has(n)) el.remove();
    }
    for (const v of list) {
      let tile = existing.get(v.name);
      if (!tile) {
        tile = createVMTile(v);
        grid.appendChild(tile);
      }
      updateVMTile(tile, v);
      // Clear stale embedded viewer state when a VM stops or changes SPICE port on restart.
      if (v.state !== "running" && state.embeddedLG[v.name]) {
        delete state.embeddedLG[v.name];
        delete state.embeddedPort?.[v.name];
        if (StudioAPI.isNative()) StudioAPI.nativeStopLG(v.name);
      }
      if (!state.embeddedPort) state.embeddedPort = {};
      if (v.state === "running" && state.embeddedLG[v.name] && state.embeddedPort[v.name] && v.spice_port && state.embeddedPort[v.name] !== v.spice_port) {
        delete state.embeddedLG[v.name];
        if (StudioAPI.isNative()) StudioAPI.nativeStopLG(v.name);
      }
      // Automatically embed full-performance native Looking Glass (or native SPICE) on every running VM!
      if (v.state === "running" && StudioAPI.isNative() && !state.embeddedLG[v.name] && !state.userStoppedLG[v.name]) {
        if (v.kvmfr_ready || v.spice_port > 0) {
          state.embeddedLG[v.name] = "starting";
          state.embeddedPort[v.name] = v.spice_port || 0;
          const targetName = v.name;
          requestAnimationFrame(() => embedLookingGlass(targetName, false));
        }
      }
    }
    syncEmbeddedLGRects();
  }

  function createVMTile(v) {
    const tile = document.createElement("div");
    tile.className = "vm-tile";
    tile.dataset.vm = v.name;
    tile.innerHTML = `
      <div class="tile-head">
        <div class="tile-hl">
          <span class="dot"></span>
          <span class="tile-name">${esc(v.name)}</span>
          <span class="tile-meta" data-role="meta"></span>
        </div>
        <div class="tile-hr">
          <button class="micro-btn" data-tact="lg-embed" title="Embed Looking Glass directly in pane">LG</button>
          <button class="micro-btn" data-tact="snap" title="Screenshot">📷</button>
          <button class="micro-btn" data-tact="fullscreen" title="Seamless Fullscreen (F11)">⛶</button>
          <button class="micro-btn" data-tact="focus" title="Single VM View (1×1)">1×1</button>
        </div>
      </div>
      <div class="tile-screen" data-role="screen">
        <img class="tile-img hidden" data-role="img" alt="VM screen" />
        <div class="tile-placeholder" data-role="placeholder"></div>
        <div class="tile-overlay" data-role="overlay"></div>
      </div>`;
    bindScreenInput(tile.querySelector('[data-role="screen"]'), v.name);
    tile.querySelector(".tile-head").addEventListener("dblclick", () => enterFullscreen(v.name));
    tile.addEventListener("click", (e) => {
      const btn = e.target.closest("[data-tact]");
      if (btn) {
        e.stopPropagation();
        if (btn.dataset.tact === "focus") { setFocusedVM(v.name); setLayout("focus"); }
        else if (btn.dataset.tact === "fullscreen") enterFullscreen(v.name);
        else if (btn.dataset.tact === "snap") openLightbox(`/api/vms/${encodeURIComponent(v.name)}/frame?format=png&force=1&t=${Date.now()}`);
        else if (btn.dataset.tact === "lg-embed") embedLookingGlass(v.name);
        return;
      }
      setFocusedVM(v.name);
    });
    return tile;
  }

  function updateVMTile(tile, v) {
    tile.classList.toggle("focused", v.name === state.focusedVM);
    tile.querySelector(".dot").className = "dot " + (state.embeddedLG[v.name] ? "embedded" : v.state);
    const dim = state.frameDims[v.name];
    const src = state.embeddedLG[v.name] === "spice_embedded"
      ? "Native SPICE · Full FPS"
      : (state.embeddedLG[v.name] ? "Looking Glass · Full FPS" : (dim ? `${dim.w}×${dim.h} FB` : v.state));
    tile.querySelector('[data-role="meta"]').textContent = `${src}${v.ip ? " · " + v.ip : ""}`;

    const ph = tile.querySelector('[data-role="placeholder"]');
    const img = tile.querySelector('[data-role="img"]');
    if (state.embeddedLG[v.name]) {
      img.classList.add("hidden");
      ph.classList.remove("hidden");
      ph.innerHTML = `<div class="mono-dim">${state.embeddedLG[v.name] === "spice_embedded" ? "Native SPICE active (Full FPS)" : "Native Looking Glass active (Full FPS)"}</div>`;
    } else if (v.state !== "running") {
      img.classList.add("hidden");
      ph.classList.remove("hidden");
      ph.innerHTML = `<div class="mono-dim"><strong>${esc(v.name)}</strong> is ${esc(v.state)}</div>
        <button class="abtn abtn-sm abtn-primary" data-start="${esc(v.name)}">▶ Start VM</button>`;
      ph.querySelector("[data-start]")?.addEventListener("click", (e) => { e.stopPropagation(); startVM(v.name); });
    } else if (!img.src) {
      ph.classList.remove("hidden");
      ph.innerHTML = `<div class="mono-dim">Connecting to ${v.kvmfr_ready ? "Looking Glass LGMP" : "QEMU display"}…</div>`;
    }
  }

  function bindScreenInput(screen, vmName) {
    let dragStart = null;
    const mapPoint = (e) => {
      const img = screen.querySelector('[data-role="img"]');
      const rect = img.getBoundingClientRect();
      if (!rect.width || !rect.height) return null;
      const dims = state.frameDims[vmName] || { w: img.naturalWidth || 1280, h: img.naturalHeight || 800 };
      const rx = (e.clientX - rect.left) / rect.width;
      const ry = (e.clientY - rect.top) / rect.height;
      if (rx < 0 || rx > 1 || ry < 0 || ry > 1) return null;
      return { x: Math.round(rx * dims.w), y: Math.round(ry * dims.h), w: dims.w, h: dims.h };
    };
    screen.addEventListener("mousemove", (e) => {
      if (vmName !== state.focusedVM) return;
      const pt = mapPoint(e);
      $("mf-cursor").textContent = pt ? `(${pt.x}, ${pt.y})` : "";
    });
    screen.addEventListener("mousedown", (e) => {
      setFocusedVM(vmName);
      const pt = mapPoint(e);
      if (pt) dragStart = { ...pt, button: e.button };
    });
    screen.addEventListener("mouseup", async (e) => {
      const pt = mapPoint(e);
      if (!pt || !dragStart) { dragStart = null; return; }
      const dist = Math.hypot(pt.x - dragStart.x, pt.y - dragStart.y);
      const btn = e.button === 2 ? "right" : e.button === 1 ? "middle" : "left";
      try {
        if (dist > 14 && btn === "left") {
          await StudioAPI.sendInput(vmName, { kind: "drag", x: dragStart.x, y: dragStart.y, x2: pt.x, y2: pt.y, width: pt.w, height: pt.h });
          showOverlay(vmName, { kind: "drag", x: pt.x, y: pt.y, width: pt.w, height: pt.h, label: `drag (${dragStart.x},${dragStart.y})→(${pt.x},${pt.y})` });
        } else {
          await StudioAPI.sendInput(vmName, { kind: "click", x: pt.x, y: pt.y, width: pt.w, height: pt.h, button: btn });
          showOverlay(vmName, { kind: "click", x: pt.x, y: pt.y, width: pt.w, height: pt.h, label: `click (${pt.x},${pt.y})` });
        }
      } catch (err) { toast(err.message, "err"); }
      dragStart = null;
    });
    screen.addEventListener("dblclick", async (e) => {
      const pt = mapPoint(e);
      if (pt) StudioAPI.sendInput(vmName, { kind: "double_click", x: pt.x, y: pt.y, width: pt.w, height: pt.h, button: "left" }).catch(() => {});
    });
    screen.addEventListener("contextmenu", (e) => e.preventDefault());
    screen.addEventListener("wheel", (e) => {
      const pt = mapPoint(e);
      if (!pt) return;
      e.preventDefault();
      StudioAPI.sendInput(vmName, { kind: "scroll", x: pt.x, y: pt.y, width: pt.w, height: pt.h, dy: e.deltaY > 0 ? 3 : -3 }).catch(() => {});
    }, { passive: false });
  }

  function showOverlay(vmName, ov) {
    const tile = document.querySelector(`.vm-tile[data-vm="${CSS.escape(vmName)}"]`);
    if (!tile) return;
    const overlay = tile.querySelector('[data-role="overlay"]');
    const img = tile.querySelector('[data-role="img"]');
    overlay.innerHTML = "";
    if (ov.width > 0 && ov.height > 0 && (ov.x || ov.y) && img && !img.classList.contains("hidden")) {
      const ir = img.getBoundingClientRect();
      const sr = overlay.getBoundingClientRect();
      const dot = document.createElement("div");
      dot.className = "hud-reticle";
      dot.style.left = `${(ir.left - sr.left) + (ov.x / ov.width) * ir.width}px`;
      dot.style.top = `${(ir.top - sr.top) + (ov.y / ov.height) * ir.height}px`;
      overlay.appendChild(dot);
    }
    if (ov.label) {
      const b = document.createElement("div");
      b.className = "hud-badge";
      b.textContent = ov.label;
      overlay.appendChild(b);
    }
    setTimeout(() => { overlay.innerHTML = ""; }, 2000);
  }

  let frameTimer = null;
  function restartFrameLoop() {
    if (frameTimer) clearInterval(frameTimer);
    if (state.fpsMs <= 0) return;
    frameTimer = setInterval(pollFrames, state.fpsMs);
    pollFrames();
  }

  function pollFrames() {
    for (const v of visibleVMs()) {
      if (v.state !== "running" || state.embeddedLG[v.name] || state.frameBusy[v.name]) continue;
      state.frameBusy[v.name] = true;
      fetch(`/api/vms/${encodeURIComponent(v.name)}/frame?quality=78&t=${Date.now()}`)
        .then(async (resp) => {
          if (!resp.ok) return;
          const w = parseInt(resp.headers.get("X-Frame-Width") || "0", 10);
          const h = parseInt(resp.headers.get("X-Frame-Height") || "0", 10);
          const src = resp.headers.get("X-Frame-Source") || "qemu-framebuffer";
          const blob = await resp.blob();
          const url = URL.createObjectURL(blob);
          const prev = state.frameURLs[v.name];
          state.frameURLs[v.name] = url;
          if (w > 0 && h > 0) state.frameDims[v.name] = { w, h, source: src };
          const tile = document.querySelector(`.vm-tile[data-vm="${CSS.escape(v.name)}"]`);
          if (tile && !state.embeddedLG[v.name]) {
            const img = tile.querySelector('[data-role="img"]');
            img.src = url;
            img.classList.remove("hidden");
            tile.querySelector('[data-role="placeholder"]').classList.add("hidden");
            updateVMTile(tile, v);
          }
          if (v.name === state.focusedVM) syncMonitorFooter();
          if (prev) URL.revokeObjectURL(prev);
        })
        .catch(() => {})
        .finally(() => { state.frameBusy[v.name] = false; });
    }
  }

  // ─── Bottom Adobe Console / Timeline Dock ──────────────────────────────────

  function openBottomTab(tab) {
    $("bottom-dock").classList.remove("collapsed");
    document.querySelectorAll("[data-btab]").forEach((b) => b.classList.toggle("active", b.dataset.btab === tab));
    document.querySelectorAll(".bpane").forEach((p) => p.classList.toggle("active", p.id === "bpane-" + tab));
    if (tab === "files") refreshGuestFiles();
    setTimeout(syncEmbeddedLGRects, 30);
  }

  function openLeftTab(tab) {
    $("left-dock").classList.remove("collapsed");
    document.querySelectorAll("[data-ltab]").forEach((b) => b.classList.toggle("active", b.dataset.ltab === tab));
    document.querySelectorAll(".lpane").forEach((p) => p.classList.toggle("active", p.id === "lpane-" + tab));
  }

  function openPresetBuilder(presetName, mediaPath = "") {
    openBottomTab("builder");
    const p = state.presets.find((x) => x.name === presetName);
    if (p) {
      $("preset-select").value = p.name;
      $("vmfile-editor").value = p.content;
    }
    if (mediaPath) $("build-base").value = mediaPath;
  }

  async function quickBuildUbuntu() {
    const p = state.presets.find((x) => x.name === "linux-microvm");
    if (!p) return openBottomTab("builder");
    const name = "ubuntu-" + Math.random().toString(36).slice(2, 6);
    openBottomTab("logs");
    toast(`Building & starting ${name}…`);
    try {
      await StudioAPI.buildVM({ vmfile: p.content, name, start: true, force: true });
    } catch (err) { toast(err.message, "err"); }
  }

  function renderDrawerVMSelect() {
    const locals = localVMs();
    const sel = $("drawer-vm-select");
    const cur = sel.value || state.focusedVM;
    sel.innerHTML = locals.length
      ? locals.map((v) => `<option value="${esc(v.name)}">${esc(v.name)} (${esc(v.state)})</option>`).join("")
      : `<option value="">No local VMs</option>`;
    if (cur && locals.some((v) => v.name === cur)) sel.value = cur;
    $("term-prompt").textContent = (sel.value || "vmfe") + "$";
  }

  async function runTerminalCommand(cmd) {
    const vmName = $("drawer-vm-select").value || state.focusedVM;
    if (!vmName) return toast("Select a running local VM first", "err");
    const out = $("term-output");
    const entry = document.createElement("div");
    entry.className = "term-entry";
    entry.innerHTML = `<div class="term-cmd-line">${esc(vmName)}$ ${esc(cmd)}</div><div class="mono-dim">running…</div>`;
    out.appendChild(entry);
    out.scrollTop = out.scrollHeight;
    try {
      const res = await StudioAPI.execGuest(vmName, cmd, $("term-cwd").value.trim());
      entry.innerHTML = `<div class="term-cmd-line">${esc(vmName)}$ ${esc(cmd)} <span class="mono-dim">[exit ${res.exit_code}]</span></div>`
        + (res.stdout ? `<div>${esc(res.stdout)}</div>` : "")
        + (res.stderr ? `<div class="term-err">${esc(res.stderr)}</div>` : "");
    } catch (err) {
      entry.innerHTML = `<div class="term-cmd-line">${esc(vmName)}$ ${esc(cmd)}</div><div class="term-err">${esc(err.message)}</div>`;
    }
    out.scrollTop = out.scrollHeight;
  }

  async function refreshGuestFiles() {
    const vmName = $("drawer-vm-select").value || state.focusedVM;
    const listEl = $("files-list");
    if (!vmName) { listEl.innerHTML = `<div class="mono-dim" style="padding:8px">No running local VM selected.</div>`; return; }
    const p = $("files-path").value.trim() || "/";
    listEl.innerHTML = `<div class="mono-dim" style="padding:8px">Loading ${esc(p)}…</div>`;
    try {
      const res = await StudioAPI.listFiles(vmName, p);
      const entries = res.entries || [];
      listEl.innerHTML = entries.length === 0
        ? `<div class="mono-dim" style="padding:8px">(empty)</div>`
        : entries.map((e) => `<div class="file-item" data-path="${esc(e.path)}" data-dir="${e.is_dir ? "1" : "0"}">
            <span>${e.is_dir ? "📁" : "📄"} ${esc(e.name)}</span>
            <span class="mono-dim">${e.is_dir ? "dir" : formatBytes(e.size)}</span>
          </div>`).join("");
    } catch (err) {
      listEl.innerHTML = `<div class="term-err" style="padding:8px">${esc(err.message)}</div>`;
    }
  }

  async function openGuestFile(path) {
    const vmName = $("drawer-vm-select").value || state.focusedVM;
    try {
      const res = await StudioAPI.readFile(vmName, path);
      state.currentFilePath = path;
      $("file-editor-path").textContent = `${vmName}:${path}`;
      $("file-editor").value = res.content || "";
    } catch (err) { toast(err.message, "err"); }
  }

  function renderSwarmBoard(sw) {
    state.activeSwarmId = sw.id;
    $("swarm-board-empty").classList.add("hidden");
    $("swarm-board-content").classList.remove("hidden");
    $("sb-title").textContent = sw.title;
    $("sb-meta").textContent = `${sw.id} · ${sw.strategy} · ${sw.mode} · ${(sw.workers || []).length} VM worker(s)`;
    const st = $("sb-status");
    st.textContent = sw.status;
    st.className = "status-tag " + sw.status;

    const planEl = $("sb-plan");
    planEl.classList.toggle("hidden", !sw.plan);
    if (sw.plan) planEl.textContent = "Coordinator Plan: " + sw.plan;

    $("sb-workers").innerHTML = (sw.workers || []).map((w) => `<div class="track-row" data-wsess="${esc(w.session_id || "")}" data-wvm="${esc(w.vm || "")}">
      <div class="track-vm"><span class="dot ${esc(w.status)}" style="display:inline-block;margin-right:6px"></span>${esc(w.vm || w.template || w.id)}</div>
      <div class="track-body">
        <div class="track-task">${esc(w.subtask)}</div>
        <div class="track-out">${esc(w.last_error || w.output || (w.steps ? `${w.steps} steps` : w.status))}</div>
      </div>
      <span class="status-tag ${esc(w.status)}">${esc(w.status)}</span>
    </div>`).join("");

    const sumEl = $("sb-summary");
    sumEl.classList.toggle("hidden", !sw.summary);
    if (sw.summary) sumEl.innerHTML = "<strong>Swarm Report</strong>\n\n" + renderMarkdown(sw.summary);
  }

  // ─── Right Codex / OpenCode AI Studio Dock ─────────────────────────────────

  function renderSessionSelect() {
    const sel = $("session-select");
    if (!sel) return;
    const opts = [`<option value="">+ New AI Session</option>`]
      .concat(state.sessions.slice(0, 30).map((s) => `<option value="${esc(s.id)}">${esc(s.title)}</option>`));
    sel.innerHTML = opts.join("");
    sel.value = state.activeSessionId || "";
  }

  function renderModelsSelect() {
    const sel = $("model-select");
    const cur = sel.value;
    sel.innerHTML = state.models.map((m) => `<option value="${esc(m.id)}">${esc(m.name)}</option>`).join("");
    if (cur && state.models.some((m) => m.id === cur)) {
      sel.value = cur;
    } else {
      const def = state.models.find((m) => m.is_default) || state.models[0];
      if (def) sel.value = def.id;
    }
    renderAppbarChips();
  }

  function renderTargetChips() {
    const targets = activeTargetVMs();
    $("target-chips").innerHTML = targets.length
      ? targets.map((t) => `<span class="tchip">@${esc(t)}</span>`).join("")
      : `<span class="mono-dim">Host + Auto-VM</span>`;
  }

  function renderSwarmTemplates() {
    const tplOpts = state.templates.map((t) => `<option value="${esc(t.name)}">Template: ${esc(t.name)} (${esc(t.os)})</option>`).join("");
    $("inline-swarm-tpl").innerHTML = `<option value="">Auto (reuse VMs or build Ubuntu template)</option>` + tplOpts;
    $("sw-template").innerHTML = `<option value="">Auto (use template or build linux-microvm)</option>` + tplOpts;
  }

  function activeTargetVMs() {
    const locals = new Set(localVMs().map((v) => v.name));
    const arr = Array.from(state.selectedVMs).filter((n) => locals.has(n));
    if (arr.length > 0) return arr;
    return state.focusedVM && locals.has(state.focusedVM) ? [state.focusedVM] : [];
  }

  async function selectSession(id) {
    try {
      const data = await StudioAPI.getSession(id);
      state.activeSessionId = data.session.id;
      state.messages = data.messages || [];
      if (data.session.mode) setMode(data.session.mode);
      updateAgentStatusUI(data.active || { running: false });
      renderMessages();
      renderLibrary();
    } catch (err) { toast(err.message, "err"); }
  }

  function renderMessages() {
    const el = $("chat-timeline");
    if (state.messages.length === 0) {
      el.innerHTML = `<div class="msg-card role-assistant">
        <div class="msg-meta"><span>NOCA STUDIO AGENT</span><span>READY</span></div>
        <div class="msg-body">Prompt anything — build &amp; install Linux or Windows VMs, embed Looking Glass, control desktops visually, run host setup scripts, or spin up arbitrarily sized multi-VM AI swarms.</div>
        <div class="starter-chips">
          ${STARTER_PROMPTS.map((p, i) => `<button class="starter-chip" data-starter="${i}">${esc(p)}</button>`).join("")}
        </div>
      </div>`;
      el.querySelectorAll("[data-starter]").forEach((b) => {
        b.addEventListener("click", () => {
          $("prompt-input").value = STARTER_PROMPTS[parseInt(b.dataset.starter, 10)];
          sendPrompt();
        });
      });
      return;
    }
    el.innerHTML = state.messages.map(renderMessageCard).join("");
    el.scrollTop = el.scrollHeight;
  }

  function renderMessageCard(m) {
    const think = m.thinking ? `<details class="think-box"><summary>▸ Reasoning</summary><pre>${esc(m.thinking)}</pre></details>` : "";
    const tools = (m.tool_calls || []).map((tc) => {
      const argsStr = tc.args ? JSON.stringify(tc.args) : "";
      const outStr = tc.error ? "ERROR: " + tc.error : (tc.result || "");
      const thumb = tc.image_data ? `<img class="tool-thumb" src="${tc.image_data}" data-zoom="1" alt="Screenshot" />` : "";
      return `<div class="tool-card status-${esc(tc.status)}">
        <div class="tool-head">
          <span class="tool-name">${esc(tc.name)}${tc.vm ? " @" + esc(tc.vm) : ""}</span>
          <span class="mono-dim">${esc(tc.status)}${tc.duration_ms ? " · " + tc.duration_ms + "ms" : ""}</span>
        </div>
        ${argsStr ? `<div class="tool-args">${esc(argsStr)}</div>` : ""}
        ${outStr ? `<div class="tool-res">${esc(outStr)}</div>` : ""}
        ${thumb}
      </div>`;
    }).join("");
    const tag = m.meta?.model || m.meta?.engine || m.meta?.mode || "";
    return `<div class="msg-card role-${esc(m.role)}">
      <div class="msg-meta"><span>${esc(m.role)}</span><span>${esc(tag)}</span></div>
      ${think}
      ${m.content ? `<div class="msg-body">${renderMarkdown(m.content)}</div>` : ""}
      ${tools}
    </div>`;
  }

  function upsertMessage(msg) {
    if (msg.session_id !== state.activeSessionId) return;
    const idx = state.messages.findIndex((m) => m.id === msg.id);
    if (idx >= 0) state.messages[idx] = msg; else state.messages.push(msg);
    renderMessages();
  }

  function updateAgentStatusUI(st) {
    const running = Boolean(st.running || (st.status && !["idle", "cancelled", "error"].includes(st.status)));
    state.agentStatus = { ...state.agentStatus, ...st, running };
    $("agent-status-bar").classList.toggle("hidden", !running);
    $("btn-inject").classList.toggle("hidden", !running);
    if (running) {
      $("agent-status-text").textContent = `${st.status || "running"}${st.step ? " · step " + st.step : ""}${st.detail ? " · " + st.detail : ""}`;
      $("btn-agent-pause").textContent = st.paused ? "Resume" : "Pause";
    }
  }

  function showApprovalBanner(pa) {
    if (pa.session_id && pa.session_id !== state.activeSessionId) return;
    const box = $("approval-banner");
    box.classList.remove("hidden");
    box.innerHTML = `<div><strong>Approve Tool:</strong> <code>${esc(pa.tool)}</code> ${pa.vm ? "on <code>" + esc(pa.vm) + "</code>" : ""}</div>
      <div class="mono-dim">${esc(JSON.stringify(pa.args || {}))}</div>
      <div style="display:flex;gap:6px">
        <button class="abtn abtn-sm abtn-primary" data-dec="1">Approve</button>
        <button class="abtn abtn-sm abtn-danger" data-dec="0">Deny</button>
      </div>`;
    box.querySelectorAll("[data-dec]").forEach((b) => {
      b.addEventListener("click", async () => {
        await StudioAPI.decideApproval(pa.id, b.dataset.dec === "1");
        box.classList.add("hidden");
      });
    });
  }

  // ─── Prompt Dispatch & Slash Commands ──────────────────────────────────────

  async function sendPrompt() {
    const ta = $("prompt-input");
    const raw = ta.value.trim();
    if (!raw) return;
    hideAutocomplete();

    if (raw.startsWith("/")) {
      if (await handleSlash(raw)) { ta.value = ""; return; }
    }

    const mentions = Array.from(raw.matchAll(/@([A-Za-z0-9_.-]+)/g)).map((m) => m[1]);
    const localSet = new Set(localVMs().map((v) => v.name));
    const mentioned = mentions.filter((m) => localSet.has(m));
    const targets = mentioned.length > 0 ? mentioned : activeTargetVMs();

    if (state.mode === "swarm") {
      ta.value = "";
      const size = parseInt($("inline-swarm-size").value || "0", 10);
      const tpl = $("inline-swarm-tpl").value;
      await launchSwarm({
        goal: raw,
        strategy: $("inline-swarm-strategy").value,
        mode: "computer-use",
        model_id: $("model-select").value,
        targets: tpl ? [] : targets,
        spawn_template: tpl,
        spawn_count: tpl ? Math.max(1, size || 2) : 0,
        swarm_size: size,
        auto_build_preset: "linux-microvm",
        auto_cleanup: $("inline-swarm-cleanup").checked,
        attach_screens: $("chk-attach-screen").checked,
      });
      return;
    }

    ta.value = "";
    try {
      const res = await StudioAPI.prompt(state.activeSessionId || "new", {
        prompt: raw,
        mode: state.mode,
        targets,
        model_id: $("model-select").value,
        attach_screens: $("chk-attach-screen").checked,
        require_approval: $("chk-approve").checked,
      });
      state.activeSessionId = res.session.id;
      upsertMessage(res.message);
      refreshAll();
    } catch (err) { toast("Prompt failed: " + err.message, "err"); }
  }

  async function handleSlash(raw) {
    const [cmd, ...rest] = raw.split(/\s+/);
    const arg = rest.join(" ").trim();
    const vm = state.focusedVM;
    switch (cmd.toLowerCase()) {
      case "/swarm":
        if (!arg) { openSwarmModal(); return true; }
        await launchSwarm({
          goal: arg,
          strategy: "coordinator",
          mode: "computer-use",
          model_id: $("model-select").value,
          targets: activeTargetVMs(),
          swarm_size: 0,
          auto_build_preset: "linux-microvm",
          auto_cleanup: true,
          attach_screens: true,
        });
        return true;
      case "/build": {
        const preset = rest[0] || "linux-microvm";
        const name = rest[1] || ("vm-" + Math.random().toString(36).slice(2, 6));
        const p = state.presets.find((x) => x.name === preset);
        if (!p) { openBottomTab("builder"); return true; }
        openBottomTab("logs");
        await StudioAPI.buildVM({ vmfile: p.content, name, start: true, force: true });
        toast(`Building ${name} (${preset})…`);
        return true;
      }
      case "/screenshot":
        if (!vm) { toast("No VM focused", "err"); return true; }
        openLightbox(`/api/vms/${encodeURIComponent(vm)}/frame?format=png&force=1&t=${Date.now()}`);
        return true;
      case "/exec":
        openBottomTab("terminal");
        if (arg) await runTerminalCommand(arg);
        return true;
      case "/spawn": {
        const tpl = rest[0] || state.templates[0]?.name || "";
        const n = Math.max(1, parseInt(rest[1] || "1", 10) || 1);
        if (!tpl) { toast("No template available", "err"); return true; }
        for (let i = 0; i < n; i++) await spawnFromTemplate(tpl);
        return true;
      }
      case "/lg":
        if (vm) await embedLookingGlass(vm);
        return true;
      case "/start":
        if (vm) await startVM(vm);
        return true;
      case "/stop":
        if (vm) await stopVM(vm);
        return true;
      case "/model":
        openModelsModal();
        return true;
      case "/clear":
        state.activeSessionId = "";
        state.messages = [];
        renderMessages();
        renderLibrary();
        return true;
      default:
        return false;
    }
  }

  // ─── Autocomplete ──────────────────────────────────────────────────────────

  function updateAutocomplete() {
    const val = $("prompt-input").value;
    const pop = $("autocomplete-popup");
    const slashM = val.match(/^(\/[a-z]*)$/i);
    const atM = val.match(/@([A-Za-z0-9_.-]*)$/);
    let items = [];
    if (slashM) {
      const q = slashM[1].toLowerCase();
      items = SLASH_COMMANDS.filter((c) => c.cmd.startsWith(q)).map((c) => ({ insert: c.cmd + " ", label: c.cmd, desc: c.desc, all: true }));
    } else if (atM) {
      const q = atM[1].toLowerCase();
      items = localVMs().filter((v) => v.name.toLowerCase().includes(q)).map((v) => ({ insert: "@" + v.name + " ", label: "@" + v.name, desc: `${v.os} · ${v.state}`, at: true }));
    }
    state.acItems = items;
    state.acIndex = 0;
    pop.classList.toggle("hidden", items.length === 0);
    pop.innerHTML = items.map((it, i) => `<div class="ac-item ${i === 0 ? "selected" : ""}" data-idx="${i}"><span>${esc(it.label)}</span><span class="mono-dim">${esc(it.desc)}</span></div>`).join("");
  }

  function applyAutocomplete(idx) {
    const it = state.acItems[idx];
    if (!it) return;
    const ta = $("prompt-input");
    if (it.all) ta.value = it.insert;
    else if (it.at) ta.value = ta.value.replace(/@[A-Za-z0-9_.-]*$/, it.insert);
    hideAutocomplete();
    ta.focus();
  }

  function hideAutocomplete() {
    state.acItems = [];
    $("autocomplete-popup").classList.add("hidden");
  }

  // ─── Core Actions ──────────────────────────────────────────────────────────

  function setFocusedVM(name) {
    state.focusedVM = name;
    if (state.selectedVMs.size === 0 && name) state.selectedVMs.add(name);
    renderLibrary();
    renderVMTabs();
    renderVMGrid();
    syncMonitorFooter();
    renderDrawerVMSelect();
    renderTargetChips();
  }

  function setLayout(layout) {
    state.layout = layout;
    document.querySelectorAll("#layout-switcher .seg-btn").forEach((b) => b.classList.toggle("active", b.dataset.layout === layout));
    renderVMGrid();
    pollFrames();
  }

  function setWorkspace(ws) {
    document.querySelectorAll("#ws-strip .ws-tab").forEach((b) => b.classList.toggle("active", b.dataset.ws === ws));
    if (ws === "studio") { setLayout("focus"); openBottomTab("terminal"); }
    else if (ws === "wall") {
      localVMs().forEach((v) => state.selectedVMs.add(v.name));
      setLayout(localVMs().length <= 2 ? "split" : localVMs().length <= 4 ? "quad" : "wall");
      $("bottom-dock").classList.add("collapsed");
    } else if (ws === "swarm") {
      setMode("swarm");
      openBottomTab("swarm");
      if (localVMs().length > 1) setLayout("split");
    } else if (ws === "builder") {
      openBottomTab("builder");
      openLeftTab("media");
    }
    setTimeout(syncEmbeddedLGRects, 40);
  }

  function setMode(mode) {
    state.mode = mode;
    document.querySelectorAll("#right-dock [data-mode]").forEach((b) => b.classList.toggle("active", b.dataset.mode === mode));
    $("swarm-inline-opts").classList.toggle("hidden", mode !== "swarm");
    $("btn-send").textContent = mode === "swarm" ? "⚡ Launch" : "Send ↵";
  }

  async function testActiveModel(modelID) {
    const id = modelID || $("model-select").value;
    const chip = $("chip-model");
    chip.textContent = "Testing…";
    chip.className = "chip chip-btn warn";
    try {
      const res = await StudioAPI.testModel(id);
      chip.dataset.tested = "1";
      if (res.ok) {
        chip.textContent = `● Ready (${res.latency_ms}ms)`;
        chip.className = "chip chip-btn ok";
        toast(`Model OK (${res.latency_ms}ms): ${res.reply}`, "ok");
      } else {
        chip.textContent = "● Error";
        chip.className = "chip chip-btn err";
        toast("Model test failed: " + res.error, "err");
      }
    } catch (err) {
      chip.textContent = "● Error";
      chip.className = "chip chip-btn err";
      toast(err.message, "err");
    }
  }

  async function startVM(name) {
    try { toast(`Starting ${name}…`); await StudioAPI.startVM(name); toast(`Started ${name}`, "ok"); await refreshAll(); }
    catch (err) { toast(err.message, "err"); }
  }

  async function stopVM(name) {
    if (state.embeddedLG[name]) { StudioAPI.nativeStopLG(name); delete state.embeddedLG[name]; }
    try { toast(`Stopping ${name}…`); await StudioAPI.stopVM(name); toast(`Stopped ${name}`); await refreshAll(); }
    catch (err) { toast(err.message, "err"); }
  }

  async function spawnFromTemplate(tpl) {
    try {
      toast(`Spawning disposable from ${tpl}…`);
      const res = await StudioAPI.spawnDisposable(tpl);
      state.selectedVMs.add(res.name);
      state.focusedVM = res.name;
      if (state.selectedVMs.size > 1 && state.layout === "focus") setLayout("split");
      toast(`Disposable ${res.name} ready`, "ok");
      await refreshAll();
    } catch (err) { toast(err.message, "err"); }
  }

  async function launchSwarm(payload) {
    try {
      const sw = await StudioAPI.launchSwarm(payload);
      toast(`Launched ${sw.id}`, "ok");
      openBottomTab("swarm");
      renderSwarmBoard(sw);
      await refreshAll();
    } catch (err) { toast("Swarm failed: " + err.message, "err"); }
  }

  // ─── Modals, Menus & Splitters ─────────────────────────────────────────────

  function closeAllMenus() {
    document.querySelectorAll(".menu-pop").forEach((m) => m.classList.add("hidden"));
    document.querySelectorAll(".menu-btn").forEach((b) => b.classList.remove("open"));
    syncEmbeddedLGRects();
  }

  function showModal(id) {
    closeAllMenus();
    $(id).classList.remove("hidden");
    StudioAPI.nativeHideAllLG();
  }

  function closeAllModals() {
    document.querySelectorAll(".modal").forEach((m) => m.classList.add("hidden"));
    syncEmbeddedLGRects();
  }

  function openSwarmModal() {
    const locals = localVMs();
    $("sw-vm-checks").innerHTML = locals.length
      ? locals.map((v) => `<label class="achk"><input type="checkbox" class="sw-vm-cb" value="${esc(v.name)}" ${state.selectedVMs.has(v.name) ? "checked" : ""} /> ${esc(v.name)} (${esc(v.state)})</label>`).join("")
      : `<span class="mono-dim">No local VMs yet — NOCA Studio will automatically build &amp; spawn fresh VMs for your swarm!</span>`;
    showModal("modal-swarm");
    $("sw-goal").focus();
  }

  function openModelsModal() {
    const el = $("models-table");
    el.innerHTML = state.models.map((m) => `<div class="model-row">
      <div style="min-width:0">
        <div><strong>${esc(m.name)}</strong> ${m.is_default ? '<span class="tag green">default</span>' : ""} <span class="tag">${esc(m.source)}</span></div>
        <div class="mono-dim">${esc(m.base_url)} · ${esc(m.model)}</div>
      </div>
      <div class="model-acts">
        <button class="micro-btn" data-test-m="${esc(m.id)}">Test</button>
        <button class="micro-btn danger-item" data-del-m="${esc(m.id)}">Delete</button>
      </div>
    </div>`).join("");
    el.querySelectorAll("[data-test-m]").forEach((b) => b.addEventListener("click", () => testActiveModel(b.dataset.testM)));
    el.querySelectorAll("[data-del-m]").forEach((b) => b.addEventListener("click", async () => {
      await StudioAPI.deleteModel(b.dataset.delM);
      await refreshAll();
      openModelsModal();
    }));
    showModal("modal-models");
  }

  function openLightbox(src) {
    $("lightbox-img").src = src;
    showModal("modal-lightbox");
  }

  function openPalette() {
    showModal("modal-palette");
    $("palette-input").value = "";
    renderPalette("");
    $("palette-input").focus();
  }

  function renderPalette(q) {
    const actions = [
      { label: "Quick Build Ubuntu 24.04 VM", hint: "VM", run: quickBuildUbuntu },
      { label: "Launch Multi-VM AI Swarm", hint: "Swarm", run: openSwarmModal },
      { label: "Test Active AI Model", hint: "Models", run: () => testActiveModel() },
      { label: "Configure AI Models & Providers", hint: "Settings", run: openModelsModal },
      { label: "Embed Native Looking Glass", hint: "Display", run: () => state.focusedVM && embedLookingGlass(state.focusedVM) },
      { label: "Workspace: Studio", hint: "View", run: () => setWorkspace("studio") },
      { label: "Workspace: Multi-VM Wall", hint: "View", run: () => setWorkspace("wall") },
      { label: "Workspace: Swarm Control", hint: "View", run: () => setWorkspace("swarm") },
      { label: "Workspace: VM Builder", hint: "View", run: () => setWorkspace("builder") },
      { label: "New AI Session", hint: "Agent", run: () => handleSlash("/clear") },
    ];
    for (const v of localVMs()) {
      actions.push({ label: `Focus VM: ${v.name}`, hint: v.state, run: () => { setFocusedVM(v.name); setLayout("focus"); } });
      actions.push({ label: `Looking Glass: ${v.name}`, hint: "LG", run: () => embedLookingGlass(v.name) });
    }
    const query = q.trim().toLowerCase();
    const list = actions.filter((a) => !query || a.label.toLowerCase().includes(query) || a.hint.toLowerCase().includes(query));
    const el = $("palette-list");
    el.innerHTML = list.map((a, i) => `<div class="pal-item" data-pi="${i}"><span>${esc(a.label)}</span><span class="mono-dim">${esc(a.hint)}</span></div>`).join("");
    el.querySelectorAll(".pal-item").forEach((r) => r.addEventListener("click", () => { closeAllModals(); list[parseInt(r.dataset.pi, 10)].run(); }));
  }

  function bindSplitters() {
    const hs = $("h-splitter");
    const bd = $("bottom-dock");
    hs.addEventListener("mousedown", (e) => {
      e.preventDefault();
      const startY = e.clientY;
      const startH = bd.getBoundingClientRect().height;
      const move = (ev) => {
        bd.classList.remove("collapsed");
        bd.style.height = Math.max(90, Math.min(window.innerHeight - 240, startH + (startY - ev.clientY))) + "px";
        syncEmbeddedLGRects();
      };
      const up = () => { window.removeEventListener("mousemove", move); window.removeEventListener("mouseup", up); };
      window.addEventListener("mousemove", move);
      window.addEventListener("mouseup", up);
    });

    const vs = $("v-splitter");
    const rd = $("right-dock");
    vs.addEventListener("mousedown", (e) => {
      e.preventDefault();
      const startX = e.clientX;
      const startW = rd.getBoundingClientRect().width;
      const move = (ev) => {
        rd.style.width = Math.max(300, Math.min(680, startW + (startX - ev.clientX))) + "px";
        syncEmbeddedLGRects();
      };
      const up = () => { window.removeEventListener("mousemove", move); window.removeEventListener("mouseup", up); };
      window.addEventListener("mousemove", move);
      window.addEventListener("mouseup", up);
    });
  }

  // ─── WebSocket Live Events ─────────────────────────────────────────────────

  function onStudioEvent(ev) {
    switch (ev.type) {
      case "session.message": if (ev.data) upsertMessage(ev.data); break;
      case "agent.state": if (ev.session_id === state.activeSessionId && ev.data) updateAgentStatusUI(ev.data); break;
      case "agent.overlay": if (ev.vm && ev.data) showOverlay(ev.vm, ev.data); break;
      case "agent.approval": if (ev.data) showApprovalBanner(ev.data); break;
      case "swarm.update":
        if (ev.data) {
          const i = state.swarms.findIndex((x) => x.id === ev.data.id);
          if (i >= 0) state.swarms[i] = ev.data; else state.swarms.unshift(ev.data);
          renderLibrary();
          if (!state.activeSwarmId || state.activeSwarmId === ev.data.id) renderSwarmBoard(ev.data);
        }
        break;
      case "build.log":
        if (ev.data?.line) {
          const pre = $("build-log");
          pre.textContent += ev.data.line + "\n";
          pre.scrollTop = pre.scrollHeight;
        }
        break;
      case "fleet.update": refreshAll(); break;
    }
  }

  // ─── Event Wiring ──────────────────────────────────────────────────────────

  function bindEvents() {
    bindSplitters();
    window.addEventListener("resize", syncEmbeddedLGRects);

    // Menus
    document.querySelectorAll("[data-menu]").forEach((btn) => {
      btn.addEventListener("click", (e) => {
        e.stopPropagation();
        const pop = $("menu-" + btn.dataset.menu);
        const wasHidden = pop.classList.contains("hidden");
        closeAllMenus();
        if (wasHidden) {
          pop.classList.remove("hidden");
          btn.classList.add("open");
          StudioAPI.nativeHideAllLG();
        }
      });
    });
    document.addEventListener("click", closeAllMenus);

    document.querySelectorAll("[data-mact]").forEach((btn) => {
      btn.addEventListener("click", async () => {
        closeAllMenus();
        const a = btn.dataset.mact;
        const vm = state.focusedVM;
        if (a === "new-vm") openBottomTab("builder");
        else if (a === "quick-ubuntu") quickBuildUbuntu();
        else if (a === "new-session") handleSlash("/clear");
        else if (a === "refresh") refreshAll();
        else if (a === "vm-start" && vm) startVM(vm);
        else if (a === "vm-stop" && vm) stopVM(vm);
        else if (a === "vm-restart" && vm) { await StudioAPI.restartVM(vm).catch((e) => toast(e.message, "err")); refreshAll(); }
        else if (a === "vm-template" && vm) {
          const tpl = prompt(`Save VM "${vm}" as TemplateVM name:`, vm + "-tpl");
          if (tpl) StudioAPI.markTemplate(vm, tpl).then(() => { toast(`Saved template ${tpl}`, "ok"); refreshAll(); }).catch((e) => toast(e.message, "err"));
        } else if (a === "vm-rm" && vm) {
          if (confirm(`Delete VM "${vm}" and its disk?`)) {
            if (state.embeddedLG[vm]) { StudioAPI.nativeStopLG(vm); delete state.embeddedLG[vm]; }
            StudioAPI.removeVM(vm).then(() => { toast(`Deleted ${vm}`); refreshAll(); }).catch((e) => toast(e.message, "err"));
          }
        } else if (a === "vm-fullscreen") enterFullscreen(vm);
        else if (a === "lg-embed" && vm) embedLookingGlass(vm);
        else if (a === "lg-embed-all") embedAllLookingGlass();
        else if (a === "lg-pop" && vm) StudioAPI.viewer(vm, { action: "launch", prefer_lg: true }).then((r) => toast(`Opened ${r.kind}`, "ok")).catch((e) => toast(e.message, "err"));
        else if (a === "lg-stop-all") {
          for (const k of Object.keys(state.embeddedLG)) state.userStoppedLG[k] = true;
          StudioAPI.nativeStopAllLG();
          state.embeddedLG = {};
          renderVMGrid();
        }
        else if (a.startsWith("layout-")) setLayout(a.replace("layout-", ""));
        else if (a === "open-swarm") openSwarmModal();
        else if (a === "tab-swarm") openBottomTab("swarm");
        else if (a === "open-models") openModelsModal();
        else if (a === "test-model") testActiveModel();
        else if (a === "palette") openPalette();
      });
    });

    document.querySelectorAll("[data-sendkey]").forEach((b) => {
      b.addEventListener("click", async () => {
        closeAllMenus();
        if (!state.focusedVM) return;
        await StudioAPI.sendInput(state.focusedVM, { kind: "key", keys: b.dataset.sendkey }).catch((e) => toast(e.message, "err"));
      });
    });

    // Workspaces & Tool Rail
    document.querySelectorAll("#ws-strip .ws-tab").forEach((b) => b.addEventListener("click", () => setWorkspace(b.dataset.ws)));
    $("btn-top-swarm").addEventListener("click", openSwarmModal);
    $("chip-gpu").addEventListener("click", async () => {
      if (state.overview?.vgsp_loaded) { toast("Open-IOV vgsp is active on host", "ok"); return; }
      toast("Loading Open-IOV vgsp on host…");
      try {
        await StudioAPI.ensureVGSP("nvidia");
        toast("Open-IOV vgsp loaded with host video coexistence!", "ok");
        await refreshAll();
      } catch (err) { toast("vGSP load failed: " + err.message, "err"); }
    });
    $("chip-model").addEventListener("click", () => testActiveModel());
    $("btn-test-model").addEventListener("click", () => testActiveModel());

    const toggleKB = () => {
      state.kbCapture = !state.kbCapture;
      $("btn-mf-kb").textContent = `⌨ KB: ${state.kbCapture ? "ON" : "Off"}`;
      $("btn-mf-kb").classList.toggle("abtn-primary", state.kbCapture);
      $("rail-kb").classList.toggle("active", state.kbCapture);
      $("rail-pointer").classList.toggle("active", !state.kbCapture);
    };
    $("rail-pointer").addEventListener("click", () => { if (state.kbCapture) toggleKB(); });
    $("rail-kb").addEventListener("click", toggleKB);
    $("btn-mf-kb").addEventListener("click", toggleKB);
    $("rail-grid").addEventListener("click", () => {
      const order = ["focus", "split", "quad", "wall", "all"];
      setLayout(order[(order.indexOf(state.layout) + 1) % order.length]);
    });
    $("rail-lg").addEventListener("click", () => state.focusedVM && embedLookingGlass(state.focusedVM));
    $("rail-fullscreen").addEventListener("click", () => state.fullscreen ? exitFullscreen() : enterFullscreen(state.focusedVM));
    $("btn-embed-all-lg").addEventListener("click", embedAllLookingGlass);
    $("btn-mf-fullscreen").addEventListener("click", () => enterFullscreen(state.focusedVM));
    $("session-select").addEventListener("change", (e) => {
      if (!e.target.value) handleSlash("/clear");
      else selectSession(e.target.value);
    });
    $("fs-vm-select").addEventListener("change", (e) => {
      setFocusedVM(e.target.value);
      renderFullscreenVMSelect();
      pollFrames();
    });
    $("btn-fs-lg").addEventListener("click", () => state.focusedVM && embedLookingGlass(state.focusedVM, false));
    $("btn-fs-ai").addEventListener("click", toggleFullscreenAI);
    $("btn-fs-kb").addEventListener("click", () => {
      state.kbCapture = !state.kbCapture;
      $("btn-fs-kb").textContent = `⌨ KB: ${state.kbCapture ? "ON" : "Off"}`;
      $("btn-fs-kb").classList.toggle("abtn-primary", state.kbCapture);
    });
    $("btn-fs-snap").addEventListener("click", () => handleSlash("/screenshot"));
    $("btn-fs-exit").addEventListener("click", exitFullscreen);
    $("rail-snap").addEventListener("click", () => handleSlash("/screenshot"));
    $("rail-new-vm").addEventListener("click", () => openBottomTab("builder"));
    $("rail-swarm").addEventListener("click", openSwarmModal);
    $("rail-palette").addEventListener("click", openPalette);
    $("rail-settings").addEventListener("click", openModelsModal);

    // Monitor Footer
    document.querySelectorAll("#layout-switcher .seg-btn").forEach((b) => b.addEventListener("click", () => setLayout(b.dataset.layout)));
    $("fps-select").addEventListener("change", (e) => { state.fpsMs = parseInt(e.target.value, 10); restartFrameLoop(); });
    $("btn-mf-start").addEventListener("click", () => state.focusedVM && startVM(state.focusedVM));
    $("btn-mf-stop").addEventListener("click", () => state.focusedVM && stopVM(state.focusedVM));
    $("btn-mf-lg-embed").addEventListener("click", () => state.focusedVM && embedLookingGlass(state.focusedVM));
    $("btn-mf-lg-pop").addEventListener("click", () => state.focusedVM && StudioAPI.viewer(state.focusedVM, { action: "launch", prefer_lg: true }).then((r) => toast(`Opened ${r.kind}`, "ok")).catch((e) => toast(e.message, "err")));
    $("btn-mf-snap").addEventListener("click", () => handleSlash("/screenshot"));

    $("vm-tabs").addEventListener("click", (e) => {
      if (e.target.closest("#btn-vmtab-add")) { openBottomTab("builder"); return; }
      const tab = e.target.closest("[data-vmtab]");
      if (tab) setFocusedVM(tab.dataset.vmtab);
    });

    // Left Dock
    document.querySelectorAll("[data-ltab]").forEach((b) => b.addEventListener("click", () => openLeftTab(b.dataset.ltab)));
    $("btn-refresh-fleet").addEventListener("click", refreshAll);
    $("btn-add-vm-side").addEventListener("click", () => openBottomTab("builder"));
    $("btn-new-swarm-side").addEventListener("click", openSwarmModal);
    $("btn-new-session").addEventListener("click", () => handleSlash("/clear"));
    $("btn-new-session-top").addEventListener("click", () => handleSlash("/clear"));
    $("btn-select-all-vms").addEventListener("click", () => {
      const running = localVMs().filter((v) => v.state === "running");
      if (state.selectedVMs.size === running.length && running.length > 0) {
        state.selectedVMs.clear();
        if (state.focusedVM) state.selectedVMs.add(state.focusedVM);
      } else { running.forEach((v) => state.selectedVMs.add(v.name)); }
      renderLibrary(); renderVMGrid(); renderTargetChips();
    });

    $("vm-list").addEventListener("click", (e) => {
      const chk = e.target.closest(".vm-chk");
      if (chk) { e.stopPropagation(); chk.checked ? state.selectedVMs.add(chk.dataset.vm) : state.selectedVMs.delete(chk.dataset.vm); renderVMGrid(); renderTargetChips(); return; }
      const btn = e.target.closest("[data-act]");
      if (btn) {
        e.stopPropagation();
        if (btn.dataset.act === "start") startVM(btn.dataset.vm);
        else if (btn.dataset.act === "stop") stopVM(btn.dataset.vm);
        else if (btn.dataset.act === "lg") embedLookingGlass(btn.dataset.vm);
        return;
      }
      const row = e.target.closest("[data-vm]");
      if (row) setFocusedVM(row.dataset.vm);
    });

    $("template-list").addEventListener("click", async (e) => {
      const btn = e.target.closest("[data-act]");
      if (!btn) return;
      if (btn.dataset.act === "spawn") spawnFromTemplate(btn.dataset.tpl);
      else if (btn.dataset.act === "clone") {
        const name = prompt(`Clone "${btn.dataset.tpl}" as:`, btn.dataset.tpl + "-vm");
        if (name) StudioAPI.cloneTemplate(btn.dataset.tpl, name, true).then(() => { toast(`Cloned ${name}`, "ok"); refreshAll(); }).catch((er) => toast(er.message, "err"));
      }
    });

    $("media-list").addEventListener("click", (e) => {
      const btn = e.target.closest("[data-use-media]");
      if (!btn) return;
      const p = btn.dataset.useMedia;
      const preset = btn.dataset.mediaKind === "iso" && /win/i.test(p) ? "windows-desktop" : "linux-microvm";
      openPresetBuilder(preset, p);
      toast(`Loaded ${p} into VM Builder`);
    });

    $("swarm-list").addEventListener("click", (e) => {
      const row = e.target.closest("[data-swarm]");
      const sw = row && state.swarms.find((x) => x.id === row.dataset.swarm);
      if (sw) { openBottomTab("swarm"); renderSwarmBoard(sw); }
    });

    $("session-list").addEventListener("click", async (e) => {
      const del = e.target.closest('[data-act="del-sess"]');
      if (del) { e.stopPropagation(); await StudioAPI.deleteSession(del.dataset.sess); if (state.activeSessionId === del.dataset.sess) handleSlash("/clear"); refreshAll(); return; }
      const row = e.target.closest("[data-sess]");
      if (row) selectSession(row.dataset.sess);
    });

    // Bottom Dock
    document.querySelectorAll("[data-btab]").forEach((b) => b.addEventListener("click", () => openBottomTab(b.dataset.btab)));
    $("btn-collapse-bottom").addEventListener("click", () => { $("bottom-dock").classList.toggle("collapsed"); setTimeout(syncEmbeddedLGRects, 30); });
    $("drawer-vm-select").addEventListener("change", (e) => { $("term-prompt").textContent = (e.target.value || "vmfe") + "$"; if ($("bpane-files").classList.contains("active")) refreshGuestFiles(); });

    $("term-form").addEventListener("submit", async (e) => {
      e.preventDefault();
      const cmd = $("term-cmd").value.trim();
      if (!cmd) return;
      state.termHistory.unshift(cmd); state.termHistIdx = -1;
      $("term-cmd").value = "";
      await runTerminalCommand(cmd);
    });
    $("term-cmd").addEventListener("keydown", (e) => {
      if (e.key === "ArrowUp" && state.termHistory.length) { state.termHistIdx = Math.min(state.termHistIdx + 1, state.termHistory.length - 1); $("term-cmd").value = state.termHistory[state.termHistIdx]; e.preventDefault(); }
      else if (e.key === "ArrowDown") { state.termHistIdx = Math.max(state.termHistIdx - 1, -1); $("term-cmd").value = state.termHistIdx >= 0 ? state.termHistory[state.termHistIdx] : ""; e.preventDefault(); }
    });

    $("btn-files-go").addEventListener("click", refreshGuestFiles);
    $("btn-files-up").addEventListener("click", () => {
      const c = $("files-path").value.trim().replace(/\/+$/, "");
      const i = c.lastIndexOf("/");
      $("files-path").value = i <= 0 ? "/" : c.slice(0, i);
      refreshGuestFiles();
    });
    $("files-list").addEventListener("click", (e) => {
      const it = e.target.closest(".file-item");
      if (!it) return;
      if (it.dataset.dir === "1") { $("files-path").value = it.dataset.path; refreshGuestFiles(); }
      else openGuestFile(it.dataset.path);
    });
    $("btn-file-save").addEventListener("click", async () => {
      const vm = $("drawer-vm-select").value || state.focusedVM;
      if (vm && state.currentFilePath) StudioAPI.writeFile(vm, state.currentFilePath, $("file-editor").value).then(() => toast("Saved to guest", "ok")).catch((e) => toast(e.message, "err"));
    });
    $("btn-file-mention").addEventListener("click", () => {
      if (state.currentFilePath) { $("prompt-input").value += ` @${$("drawer-vm-select").value || state.focusedVM} ${state.currentFilePath} `; $("prompt-input").focus(); }
    });

    $("preset-select").addEventListener("change", (e) => { const p = state.presets.find((x) => x.name === e.target.value); if (p) $("vmfile-editor").value = p.content; });
    $("btn-clear-build-log").addEventListener("click", () => { $("build-log").textContent = ""; });
    $("btn-run-build").addEventListener("click", async () => {
      const base = $("build-base").value.trim();
      const isISO = base.toLowerCase().endsWith(".iso");
      openBottomTab("logs");
      try {
        const res = await StudioAPI.buildVM({
          vmfile: $("vmfile-editor").value,
          name: $("build-name").value.trim(),
          gpu: $("build-gpu").value.trim(),
          driver: $("build-driver").value.trim(),
          desktop: $("build-desktop").checked ? "xfce" : "",
          base_image: isISO ? "" : base,
          iso: isISO ? base : "",
          start: $("build-start").checked,
          force: $("build-force").checked,
        });
        toast(`Build started for ${res.name}`, "ok");
      } catch (err) { toast(err.message, "err"); }
    });

    $("sb-workers").addEventListener("click", (e) => {
      const row = e.target.closest(".track-row");
      if (!row) return;
      if (row.dataset.wvm) setFocusedVM(row.dataset.wvm);
      if (row.dataset.wsess) selectSession(row.dataset.wsess);
    });
    $("btn-sb-cancel").addEventListener("click", () => state.activeSwarmId && StudioAPI.cancelSwarm(state.activeSwarmId));

    // Right AI Studio Dock
    document.querySelectorAll("#right-dock [data-mode]").forEach((b) => b.addEventListener("click", () => setMode(b.dataset.mode)));
    $("model-select").addEventListener("change", () => { delete $("chip-model").dataset.tested; renderAppbarChips(); });
    $("inline-swarm-size").addEventListener("input", (e) => {
      const n = parseInt(e.target.value || "0", 10);
      $("inline-swarm-size-lbl").textContent = n > 0 ? `${n} VM${n > 1 ? "s" : ""}` : "Auto";
    });
    $("btn-send").addEventListener("click", sendPrompt);
    $("btn-inject").addEventListener("click", async () => {
      const txt = $("prompt-input").value.trim();
      if (!txt || !state.activeSessionId) return;
      $("prompt-input").value = "";
      await StudioAPI.injectSession(state.activeSessionId, txt);
      toast("Guidance injected", "ok");
    });
    $("btn-agent-pause").addEventListener("click", () => state.activeSessionId && StudioAPI.pauseSession(state.activeSessionId, !state.agentStatus.paused));
    $("btn-agent-stop").addEventListener("click", () => state.activeSessionId && StudioAPI.cancelSession(state.activeSessionId));
    $("btn-snap-now").addEventListener("click", () => handleSlash("/screenshot"));
    $("btn-slash-help").addEventListener("click", () => { $("prompt-input").value = "/"; updateAutocomplete(); $("prompt-input").focus(); });
    $("prompt-input").addEventListener("input", updateAutocomplete);
    $("prompt-input").addEventListener("keydown", (e) => {
      if (state.acItems.length > 0 && (e.key === "Tab" || (e.key === "Enter" && !e.shiftKey && !e.ctrlKey))) {
        e.preventDefault(); applyAutocomplete(state.acIndex); return;
      }
      if ((e.ctrlKey || e.metaKey) && e.key === "Enter") { e.preventDefault(); sendPrompt(); }
    });
    $("autocomplete-popup").addEventListener("click", (e) => { const it = e.target.closest(".ac-item"); if (it) applyAutocomplete(parseInt(it.dataset.idx, 10)); });
    $("chat-timeline").addEventListener("click", (e) => { const img = e.target.closest("[data-zoom]"); if (img) openLightbox(img.src); });

    // Global Keys
    window.addEventListener("keydown", (e) => {
      if (e.key === "F11") { e.preventDefault(); state.fullscreen ? exitFullscreen() : enterFullscreen(state.focusedVM); return; }
      if ((e.ctrlKey || e.metaKey) && e.code === "Space" && state.fullscreen) { e.preventDefault(); toggleFullscreenAI(); return; }
      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "k") { e.preventDefault(); openPalette(); return; }
      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "b") { e.preventDefault(); $("left-dock").classList.toggle("collapsed"); setTimeout(syncEmbeddedLGRects, 30); return; }
      if (e.key === "Escape") {
        const hadModalOrMenu = Array.from(document.querySelectorAll(".modal, .menu-pop")).some((x) => !x.classList.contains("hidden"));
        closeAllMenus();
        closeAllModals();
        if (!hadModalOrMenu && state.fullscreen && state.fsAIOpen) { toggleFullscreenAI(); }
        return;
      }
      if (!state.kbCapture || !state.focusedVM) return;
      if (["INPUT", "TEXTAREA", "SELECT"].includes(document.activeElement?.tagName)) return;
      e.preventDefault();
      if (e.key.length === 1 && !e.ctrlKey && !e.altKey && !e.metaKey) {
        StudioAPI.sendInput(state.focusedVM, { kind: "type", text: e.key }).catch(() => {});
      } else {
        const mods = [];
        if (e.ctrlKey) mods.push("ctrl");
        if (e.altKey) mods.push("alt");
        if (e.shiftKey && e.key.length > 1) mods.push("shift");
        mods.push(e.key === "Enter" ? "Return" : e.key);
        StudioAPI.sendInput(state.focusedVM, { kind: "key", keys: mods.join("+") }).catch(() => {});
      }
    });

    // Modals
    document.querySelectorAll(".modal-close").forEach((b) => b.addEventListener("click", closeAllModals));
    document.querySelectorAll(".modal").forEach((m) => m.addEventListener("click", (e) => { if (e.target === m) closeAllModals(); }));
    $("palette-input").addEventListener("input", (e) => renderPalette(e.target.value));

    $("btn-launch-swarm-confirm").addEventListener("click", async () => {
      const targets = Array.from(document.querySelectorAll(".sw-vm-cb:checked")).map((c) => c.value);
      const size = parseInt($("sw-size").value || "0", 10);
      const tpl = $("sw-template").value;
      closeAllModals();
      await launchSwarm({
        goal: $("sw-goal").value.trim(),
        strategy: $("sw-strategy").value,
        mode: $("sw-mode").value,
        model_id: $("model-select").value,
        targets,
        spawn_template: tpl,
        spawn_count: tpl && targets.length === 0 ? Math.max(1, size || 2) : 0,
        swarm_size: size,
        auto_build_preset: "linux-microvm",
        auto_cleanup: $("sw-cleanup").checked,
        attach_screens: true,
      });
    });

    $("btn-save-model").addEventListener("click", async () => {
      try {
        await StudioAPI.saveModel({
          name: $("mp-name").value.trim(),
          provider_type: $("mp-provider").value,
          base_url: $("mp-url").value.trim(),
          model: $("mp-model").value.trim(),
          api_key_env: $("mp-key-env").value.trim(),
          api_key: $("mp-key").value.trim(),
          vision: $("mp-vision").checked,
          tools: $("mp-tools").checked,
          is_default: $("mp-default").checked,
          source: "custom",
        });
        $("mp-name").value = ""; $("mp-key").value = "";
        toast("Model profile saved", "ok");
        await refreshAll();
        openModelsModal();
      } catch (err) { toast(err.message, "err"); }
    });
  }

  async function init() {
    bindEvents();
    StudioAPI.connectWS(onStudioEvent, (up) => {
      const el = $("ws-indicator");
      el.textContent = up ? "● Connected" : "● Reconnecting…";
      el.style.color = up ? "var(--green-hi)" : "var(--amber)";
    });
    await Promise.all([refreshAll(), loadPresets()]);
    if (state.overview?.bootstrap_session_id) {
      await selectSession(state.overview.bootstrap_session_id);
    } else {
      renderMessages();
    }
    restartFrameLoop();
    setInterval(refreshAll, 10000);
  }

  init();
})();
