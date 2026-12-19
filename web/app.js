(() => {
  "use strict";

  const MAX_CONCURRENT_UPLOADS = 4;
  const MAX_CHUNK_RETRIES = 4;
  const MIN_CHUNK_BYTES = 4 * 1024 * 1024;      // 4 MiB floor (slow Wi-Fi / retries)
  const INITIAL_CHUNK_BYTES = 16 * 1024 * 1024; // 16 MiB starting probe
  const MAX_CHUNK_BYTES = 512 * 1024 * 1024;    // 512 MiB cap (keeps retries & browser happy)
  const CHUNK_ALIGN_BYTES = 4 * 1024 * 1024;    // Round to clean 4 MiB boundaries
  const TARGET_CHUNK_SEC = 2.0;
  const UNIT_SECONDS = {
    m: 60,
    h: 3600,
    d: 86400,
    w: 604800,
  };

  const THEME_LABELS = {
    catppuccin: "Catppuccin",
    tokyonight: "Tokyo Night",
    dracula: "Dracula",
    nord: "Nord",
    gruvbox: "Gruvbox",
    rosepine: "Rosé Pine",
    classic: "Classic",
  };
  const STORAGE_THEME_KEY = "hopscotch_theme";
  const STORAGE_MODE_KEY = "hopscotch_mode";
  const darkMediaQuery = window.matchMedia("(prefers-color-scheme: dark)");

  const state = {
    config: {
      pin_required: false,
      authenticated: true,
      default_retention_seconds: 86400,
      max_retention_seconds: 30 * 86400,
      max_file_size: 0,
    },
    theme: "catppuccin",
    modePref: "auto", // "auto" | "light" | "dark"
    ttlMode: "24h",   // "1h" | "24h" | "168h" | "custom"
    files: [],
    serverClockOffsetMs: 0,
    uploadQueue: [],
    activeUploads: 0,
    sse: null,
    pollTimer: null,
    chunkSize: INITIAL_CHUNK_BYTES,
    emaBytesPerSec: 0,
  };

  const el = {
    app: document.getElementById("app"),
    pinOverlay: document.getElementById("pin-overlay"),
    pinForm: document.getElementById("pin-form"),
    pinInput: document.getElementById("pin-input"),
    pinError: document.getElementById("pin-error"),
    statusPill: document.getElementById("status-pill"),
    statusText: document.getElementById("status-text"),
    themeWrap: document.getElementById("theme-wrap"),
    themeBtn: document.getElementById("theme-btn"),
    themeBtnLabel: document.getElementById("theme-btn-label"),
    themePopover: document.getElementById("theme-popover"),
    modeSegment: document.getElementById("mode-segment"),
    schemeList: document.getElementById("scheme-list"),
    modeToggle: document.getElementById("mode-toggle"),
    dropzone: document.getElementById("dropzone"),
    fileInput: document.getElementById("file-input"),
    expiryPresets: document.getElementById("expiry-presets"),
    customTtl: document.getElementById("custom-ttl"),
    customTtlValue: document.getElementById("custom-ttl-value"),
    customTtlUnit: document.getElementById("custom-ttl-unit"),
    customTtlHint: document.getElementById("custom-ttl-hint"),
    errorBanner: document.getElementById("error-banner"),
    uploadsSection: document.getElementById("uploads-section"),
    uploadsList: document.getElementById("uploads-list"),
    filesList: document.getElementById("files-list"),
    fileCount: document.getElementById("file-count"),
    emptyState: document.getElementById("empty-state"),
    toast: document.getElementById("toast"),
  };

  let toastTimer = null;
  function showToast(msg) {
    el.toast.textContent = msg;
    el.toast.classList.remove("hidden");
    clearTimeout(toastTimer);
    toastTimer = setTimeout(() => el.toast.classList.add("hidden"), 2200);
  }

  function showError(msg) {
    if (!msg) {
      el.errorBanner.classList.add("hidden");
      el.errorBanner.textContent = "";
      return;
    }
    el.errorBanner.textContent = msg;
    el.errorBanner.classList.remove("hidden");
  }

  // --- Theme & Dark/Light Mode ---

  function getEffectiveMode(pref) {
    if (pref === "light" || pref === "dark") return pref;
    return darkMediaQuery.matches ? "dark" : "light";
  }

  function applyAppearance() {
    const effective = getEffectiveMode(state.modePref);
    document.documentElement.dataset.theme = state.theme;
    document.documentElement.dataset.mode = effective;

    if (el.themeBtnLabel) {
      el.themeBtnLabel.textContent = THEME_LABELS[state.theme] || "Catppuccin";
    }
    if (el.modeToggle) {
      const nextLabel = effective === "dark" ? "Switch to light mode" : "Switch to dark mode";
      el.modeToggle.title = nextLabel;
      el.modeToggle.setAttribute("aria-label", nextLabel);
    }
    if (el.modeSegment) {
      el.modeSegment.querySelectorAll(".mode-seg-btn").forEach((btn) => {
        const active = btn.dataset.modePref === state.modePref;
        btn.classList.toggle("active", active);
        btn.setAttribute("aria-pressed", active ? "true" : "false");
      });
    }
    if (el.schemeList) {
      el.schemeList.querySelectorAll(".scheme-item").forEach((btn) => {
        const active = btn.dataset.scheme === state.theme;
        btn.classList.toggle("active", active);
        btn.setAttribute("aria-checked", active ? "true" : "false");
      });
    }
  }

  function setTheme(theme) {
    if (!THEME_LABELS[theme]) return;
    state.theme = theme;
    try {
      localStorage.setItem(STORAGE_THEME_KEY, theme);
    } catch {}
    applyAppearance();
  }

  function setModePref(pref) {
    if (pref !== "auto" && pref !== "light" && pref !== "dark") return;
    state.modePref = pref;
    try {
      localStorage.setItem(STORAGE_MODE_KEY, pref);
    } catch {}
    applyAppearance();
  }

  function setPopoverOpen(open) {
    el.themePopover.classList.toggle("hidden", !open);
    el.themeBtn.setAttribute("aria-expanded", open ? "true" : "false");
  }

  function setupThemeControls() {
    try {
      const savedTheme = localStorage.getItem(STORAGE_THEME_KEY);
      if (savedTheme && THEME_LABELS[savedTheme]) {
        state.theme = savedTheme;
      }
      const savedMode = localStorage.getItem(STORAGE_MODE_KEY);
      if (savedMode === "auto" || savedMode === "light" || savedMode === "dark") {
        state.modePref = savedMode;
      }
    } catch {}

    applyAppearance();

    darkMediaQuery.addEventListener("change", () => {
      if (state.modePref === "auto") {
        applyAppearance();
      }
    });

    el.modeToggle.addEventListener("click", () => {
      const current = getEffectiveMode(state.modePref);
      setModePref(current === "dark" ? "light" : "dark");
    });

    el.themeBtn.addEventListener("click", (e) => {
      e.stopPropagation();
      const isOpen = !el.themePopover.classList.contains("hidden");
      setPopoverOpen(!isOpen);
    });

    el.modeSegment.addEventListener("click", (e) => {
      const btn = e.target.closest(".mode-seg-btn");
      if (!btn) return;
      setModePref(btn.dataset.modePref);
    });

    el.schemeList.addEventListener("click", (e) => {
      const btn = e.target.closest(".scheme-item");
      if (!btn) return;
      setTheme(btn.dataset.scheme);
    });

    document.addEventListener("click", (e) => {
      if (!el.themePopover.classList.contains("hidden") && !el.themeWrap.contains(e.target)) {
        setPopoverOpen(false);
      }
    });

    document.addEventListener("keydown", (e) => {
      if (e.key === "Escape" && !el.themePopover.classList.contains("hidden")) {
        setPopoverOpen(false);
        el.themeBtn.focus();
      }
    });
  }

  // --- Formatting helpers ---

  function formatBytes(bytes) {
    if (bytes === 0) return "0 B";
    const units = ["B", "KB", "MB", "GB", "TB"];
    const i = Math.min(Math.floor(Math.log(bytes) / Math.log(1024)), units.length - 1);
    const val = bytes / Math.pow(1024, i);
    return `${val >= 100 || i === 0 ? Math.round(val) : val.toFixed(val >= 10 ? 1 : 2)} ${units[i]}`;
  }

  function nowMs() {
    return Date.now() + state.serverClockOffsetMs;
  }

  function formatAgo(isoStr) {
    const diffSec = Math.max(0, Math.floor((nowMs() - Date.parse(isoStr)) / 1000));
    if (diffSec < 45) return "just now";
    if (diffSec < 3600) return `${Math.floor(diffSec / 60)}m ago`;
    if (diffSec < 86400) {
      const h = Math.floor(diffSec / 3600);
      const m = Math.floor((diffSec % 3600) / 60);
      return m > 0 && h < 6 ? `${h}h ${m}m ago` : `${h}h ago`;
    }
    return `${Math.floor(diffSec / 86400)}d ago`;
  }

  function formatTimeLeft(isoStr) {
    const diffSec = Math.floor((Date.parse(isoStr) - nowMs()) / 1000);
    if (diffSec <= 0) return "expiring now";
    if (diffSec < 60) return "< 1m left";
    if (diffSec < 3600) return `${Math.ceil(diffSec / 60)}m left`;
    if (diffSec < 86400) {
      const h = Math.floor(diffSec / 3600);
      const m = Math.floor((diffSec % 3600) / 60);
      return m > 0 ? `${h}h ${m}m left` : `${h}h left`;
    }
    const d = Math.floor(diffSec / 86400);
    const h = Math.floor((diffSec % 86400) / 3600);
    return h > 0 ? `${d}d ${h}h left` : `${d}d left`;
  }

  function formatMaxRetention(sec) {
    if (sec % 86400 === 0) return `${sec / 86400} days`;
    if (sec % 3600 === 0) return `${sec / 3600} hours`;
    return `${Math.floor(sec / 60)} minutes`;
  }

  // --- Expiry Preset & Custom Duration Controls ---

  function setTTLMode(mode, focusCustom = false) {
    state.ttlMode = mode;
    el.expiryPresets.querySelectorAll(".preset-btn").forEach((btn) => {
      const active = btn.dataset.ttl === mode;
      btn.classList.toggle("active", active);
      btn.setAttribute("aria-pressed", active ? "true" : "false");
    });

    const isCustom = mode === "custom";
    el.customTtl.classList.toggle("hidden", !isCustom);
    if (isCustom) {
      validateCustomTTL();
      if (focusCustom) {
        el.customTtlValue.focus();
        el.customTtlValue.select();
      }
    } else {
      el.customTtl.classList.remove("invalid");
      showError("");
    }
  }

  function validateCustomTTL() {
    const maxSec = state.config.max_retention_seconds || 30 * 86400;
    const raw = el.customTtlValue.value.trim();
    const num = Number(raw);
    const unit = el.customTtlUnit.value;
    const unitSec = UNIT_SECONDS[unit] || 3600;

    if (!raw || !Number.isInteger(num) || num < 1) {
      el.customTtl.classList.add("invalid");
      el.customTtlHint.textContent = "Enter a whole number of 1 or more";
      return { valid: false, error: "Enter a valid custom expiry duration." };
    }

    const totalSec = num * unitSec;
    if (totalSec > maxSec) {
      const maxLabel = formatMaxRetention(maxSec);
      el.customTtl.classList.add("invalid");
      el.customTtlHint.textContent = `Maximum allowed is ${maxLabel}`;
      return { valid: false, error: `Custom expiry cannot exceed ${maxLabel}.` };
    }

    el.customTtl.classList.remove("invalid");
    el.customTtlHint.textContent = `Max ${formatMaxRetention(maxSec)}`;
    return { valid: true, ttl: `${num}${unit}` };
  }

  function getSelectedTTL() {
    if (state.ttlMode !== "custom") {
      return { valid: true, ttl: state.ttlMode };
    }
    return validateCustomTTL();
  }

  function setupExpiryControls(defaultSec) {
    const presetMap = { 3600: "1h", 86400: "24h", 604800: "168h" };
    if (presetMap[defaultSec]) {
      setTTLMode(presetMap[defaultSec], false);
      return;
    }

    // Non-standard server RETENTION: pre-fill Custom with the closest unit.
    if (defaultSec > 0) {
      if (defaultSec % 604800 === 0) {
        el.customTtlValue.value = String(defaultSec / 604800);
        el.customTtlUnit.value = "w";
      } else if (defaultSec % 86400 === 0) {
        el.customTtlValue.value = String(defaultSec / 86400);
        el.customTtlUnit.value = "d";
      } else if (defaultSec % 3600 === 0) {
        el.customTtlValue.value = String(defaultSec / 3600);
        el.customTtlUnit.value = "h";
      } else {
        el.customTtlValue.value = String(Math.max(1, Math.round(defaultSec / 60)));
        el.customTtlUnit.value = "m";
      }
      setTTLMode("custom", false);
    }
  }

  // --- Clipboard (works on plain HTTP LAN origins too) ---

  async function copyText(text) {
    if (navigator.clipboard && window.isSecureContext) {
      await navigator.clipboard.writeText(text);
      return;
    }
    const ta = document.createElement("textarea");
    ta.value = text;
    ta.setAttribute("readonly", "");
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.appendChild(ta);
    ta.select();
    const ok = document.execCommand("copy");
    document.body.removeChild(ta);
    if (!ok) throw new Error("copy failed");
  }

  // --- Live File List & SSE ---

  async function fetchFiles() {
    try {
      const res = await fetch("/api/files", { cache: "no-store" });
      if (res.status === 401) {
        showPinGate();
        return;
      }
      if (!res.ok) return;
      const data = await res.json();
      if (data.now) {
        state.serverClockOffsetMs = Date.parse(data.now) - Date.now();
      }
      state.files = Array.isArray(data.files) ? data.files : [];
      renderFiles();
    } catch {
      // Transient network hiccup; SSE / fallback poll will recover.
    }
  }

  function connectSSE() {
    if (state.sse) {
      state.sse.close();
      state.sse = null;
    }
    const es = new EventSource("/api/events");
    state.sse = es;

    es.addEventListener("ready", () => {
      el.statusPill.classList.remove("reconnecting");
      el.statusText.textContent = "Live";
    });

    es.addEventListener("update", () => {
      fetchFiles();
    });

    es.onopen = () => {
      el.statusPill.classList.remove("reconnecting");
      el.statusText.textContent = "Live";
      fetchFiles();
    };

    es.onerror = () => {
      el.statusPill.classList.add("reconnecting");
      el.statusText.textContent = "Reconnecting";
    };
  }

  function renderFiles() {
    el.fileCount.textContent = String(state.files.length);
    el.emptyState.classList.toggle("hidden", state.files.length > 0);

    const frag = document.createDocumentFragment();
    for (const f of state.files) {
      const li = document.createElement("li");
      li.className = "file-row";
      li.dataset.id = f.id;

      const icon = document.createElement("div");
      icon.className = "file-icon";
      icon.setAttribute("aria-hidden", "true");
      icon.innerHTML = `<svg viewBox="0 0 24 24" width="19" height="19" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round"><path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z"></path><polyline points="14 2 14 8 20 8"></polyline></svg>`;

      const main = document.createElement("div");
      main.className = "file-main";

      const name = document.createElement("div");
      name.className = "file-name";
      name.textContent = f.name;
      name.title = f.name;

      const meta = document.createElement("div");
      meta.className = "file-meta";
      const sSize = document.createElement("span");
      sSize.textContent = formatBytes(f.size);
      const sAgo = document.createElement("span");
      sAgo.dataset.uploadedAt = f.uploaded_at;
      sAgo.textContent = `uploaded ${formatAgo(f.uploaded_at)}`;
      const sLeft = document.createElement("span");
      sLeft.dataset.expiresAt = f.expires_at;
      sLeft.textContent = formatTimeLeft(f.expires_at);
      meta.append(sSize, sAgo, sLeft);

      main.append(name, meta);

      const actions = document.createElement("div");
      actions.className = "file-actions";

      const dl = document.createElement("a");
      dl.className = "btn btn-download";
      dl.href = f.download_url;
      dl.setAttribute("download", f.name);
      dl.innerHTML = `<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M12 3v12"></path><path d="m7 10 5 5 5-5"></path><path d="M5 20h14"></path></svg><span>Download</span>`;

      const copyBtn = document.createElement("button");
      copyBtn.type = "button";
      copyBtn.className = "btn btn-icon";
      copyBtn.title = "Copy direct download link";
      copyBtn.setAttribute("aria-label", `Copy link for ${f.name}`);
      copyBtn.innerHTML = `<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><path d="M10 13a5 5 0 0 0 7.54.54l3-3a5 5 0 0 0-7.07-7.07l-1.72 1.71"></path><path d="M14 11a5 5 0 0 0-7.54-.54l-3 3a5 5 0 0 0 7.07 7.07l1.71-1.71"></path></svg>`;
      copyBtn.addEventListener("click", async () => {
        const fullURL = new URL(f.download_url, window.location.origin).href;
        try {
          await copyText(fullURL);
          showToast("Download link copied");
        } catch {
          showToast("Could not copy link");
        }
      });

      const delBtn = document.createElement("button");
      delBtn.type = "button";
      delBtn.className = "btn btn-icon btn-delete";
      delBtn.title = "Delete file";
      delBtn.setAttribute("aria-label", `Delete ${f.name}`);
      const trashSVG = `<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round"><polyline points="3 6 5 6 21 6"></polyline><path d="M19 6l-1 14a2 2 0 0 1-2 2H8a2 2 0 0 1-2-2L5 6"></path><path d="M10 11v6"></path><path d="M14 11v6"></path><path d="M9 6V4a1 1 0 0 1 1-1h4a1 1 0 0 1 1 1v2"></path></svg>`;
      delBtn.innerHTML = trashSVG;

      let confirmTimer = null;
      delBtn.addEventListener("click", async () => {
        if (!delBtn.classList.contains("confirming")) {
          delBtn.classList.add("confirming");
          delBtn.textContent = "Delete?";
          confirmTimer = setTimeout(() => {
            delBtn.classList.remove("confirming");
            delBtn.innerHTML = trashSVG;
          }, 3000);
          return;
        }
        clearTimeout(confirmTimer);
        delBtn.disabled = true;
        try {
          const res = await fetch(`/api/files/${encodeURIComponent(f.id)}`, { method: "DELETE" });
          if (res.ok || res.status === 404) {
            state.files = state.files.filter((x) => x.id !== f.id);
            renderFiles();
          }
        } catch {
          delBtn.disabled = false;
          showToast("Delete failed");
        }
      });

      actions.append(dl, copyBtn, delBtn);
      li.append(icon, main, actions);
      frag.appendChild(li);
    }

    el.filesList.replaceChildren(frag);
  }

  function tickRelativeTimes() {
    el.filesList.querySelectorAll("[data-uploaded-at]").forEach((node) => {
      node.textContent = `uploaded ${formatAgo(node.dataset.uploadedAt)}`;
    });
    el.filesList.querySelectorAll("[data-expires-at]").forEach((node) => {
      node.textContent = formatTimeLeft(node.dataset.expiresAt);
    });
  }

  // --- Parallel Resumable Chunked Uploads ---

  function enqueueFiles(files) {
    showError("");
    const ttlCheck = getSelectedTTL();
    if (!ttlCheck.valid) {
      showError(ttlCheck.error);
      el.customTtlValue.focus();
      return;
    }

    const ttl = ttlCheck.ttl;
    const maxBytes = state.config.max_file_size;

    for (const file of files) {
      if (maxBytes > 0 && file.size > maxBytes) {
        showError(`"${file.name}" (${formatBytes(file.size)}) exceeds the ${formatBytes(maxBytes)} limit.`);
        continue;
      }
      const task = createUploadTask(file, ttl);
      state.uploadQueue.push(task);
    }
    pumpQueue();
  }

  function createUploadTask(file, ttl) {
    const li = document.createElement("li");
    li.className = "file-row upload-row";

    const top = document.createElement("div");
    top.className = "upload-top";

    const name = document.createElement("div");
    name.className = "file-name";
    name.textContent = file.name;
    name.title = file.name;

    const right = document.createElement("div");
    right.style.display = "flex";
    right.style.alignItems = "center";
    right.style.gap = "10px";

    const stats = document.createElement("span");
    stats.className = "upload-stats";
    stats.textContent = `Queued · ${formatBytes(file.size)}`;

    const cancelBtn = document.createElement("button");
    cancelBtn.type = "button";
    cancelBtn.className = "btn btn-icon btn-delete";
    cancelBtn.title = "Cancel upload";
    cancelBtn.setAttribute("aria-label", `Cancel ${file.name}`);
    cancelBtn.innerHTML = `<svg viewBox="0 0 24 24" width="15" height="15" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round"><line x1="18" y1="6" x2="6" y2="18"></line><line x1="6" y1="6" x2="18" y2="18"></line></svg>`;

    right.append(stats, cancelBtn);
    top.append(name, right);

    const track = document.createElement("div");
    track.className = "progress-track";
    const fill = document.createElement("div");
    fill.className = "progress-fill";
    track.appendChild(fill);

    li.append(top, track);
    el.uploadsList.appendChild(li);
    el.uploadsSection.classList.remove("hidden");

    const task = {
      file,
      ttl,
      li,
      stats,
      fill,
      canceled: false,
      sessionId: null,
      xhr: null,
    };

    cancelBtn.addEventListener("click", () => {
      task.canceled = true;
      if (task.xhr) task.xhr.abort();
      if (task.sessionId) {
        fetch(`/api/uploads/${encodeURIComponent(task.sessionId)}`, { method: "DELETE" }).catch(() => {});
      }
      removeTaskRow(task);
    });

    return task;
  }

  function removeTaskRow(task) {
    task.li.remove();
    if (el.uploadsList.children.length === 0) {
      el.uploadsSection.classList.add("hidden");
    }
  }

  function pumpQueue() {
    while (state.activeUploads < MAX_CONCURRENT_UPLOADS && state.uploadQueue.length > 0) {
      const task = state.uploadQueue.shift();
      if (task.canceled) continue;
      state.activeUploads++;
      runUpload(task).finally(() => {
        state.activeUploads--;
        pumpQueue();
      });
    }
  }

  function clampChunkSize(bytes) {
    const aligned = Math.round(bytes / CHUNK_ALIGN_BYTES) * CHUNK_ALIGN_BYTES;
    return Math.max(MIN_CHUNK_BYTES, Math.min(MAX_CHUNK_BYTES, aligned));
  }

  function recordChunkThroughput(bytesSent, durationMs) {
    // Skip tiny tail chunks so HTTP overhead doesn't skew the speed estimate.
    if (bytesSent < MIN_CHUNK_BYTES || durationMs <= 0) return;

    const bps = bytesSent / (durationMs / 1000);
    state.emaBytesPerSec = state.emaBytesPerSec > 0
      ? state.emaBytesPerSec * 0.4 + bps * 0.6
      : bps;

    const desired = state.emaBytesPerSec * TARGET_CHUNK_SEC;
    const bounded = Math.max(
      state.chunkSize * 0.5,
      Math.min(state.chunkSize * 2, desired)
    );
    state.chunkSize = clampChunkSize(bounded);
  }

  async function runUpload(task) {
    const { file, ttl } = task;
    const startedAt = performance.now();

    try {
      // 1. Initialize upload session
      const initRes = await fetch("/api/uploads", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ name: file.name, size: file.size, ttl }),
      });

      if (initRes.status === 401) {
        showPinGate();
        removeTaskRow(task);
        return;
      }
      if (!initRes.ok) {
        const errBody = await initRes.json().catch(() => ({}));
        throw new Error(errBody.error || `Upload rejected (${initRes.status})`);
      }

      const initData = await initRes.json();
      task.sessionId = initData.id;
      let offset = initData.offset || 0;

      // 2. Stream dynamically-sized chunks
      while (offset < file.size) {
        if (task.canceled) return;

        const chunkSize = state.chunkSize || INITIAL_CHUNK_BYTES;
        const end = Math.min(offset + chunkSize, file.size);
        const blob = file.slice(offset, end);

        let attempt = 0;
        while (true) {
          if (task.canceled) return;
          const chunkStart = performance.now();
          const prevOffset = offset;
          try {
            offset = await sendChunk(task, blob, offset, startedAt);
            if (attempt === 0) {
              recordChunkThroughput(offset - prevOffset, performance.now() - chunkStart);
            }
            break;
          } catch (err) {
            if (task.canceled) return;
            attempt++;
            if (attempt > MAX_CHUNK_RETRIES) throw err;

            // Back off chunk size on errors so unstable links recover faster
            state.chunkSize = clampChunkSize(state.chunkSize * 0.5);

            task.stats.textContent = `Reconnecting (${attempt}/${MAX_CHUNK_RETRIES})...`;
            await sleep(500 * attempt);

            const probe = await fetch(`/api/uploads/${encodeURIComponent(task.sessionId)}`);
            if (probe.ok) {
              const info = await probe.json();
              if (typeof info.offset === "number") {
                offset = info.offset;
                break;
              }
            }
          }
        }
      }

      if (task.canceled) return;

      // 3. Finalize upload
      task.fill.style.width = "100%";
      task.stats.textContent = "Finishing...";
      const finRes = await fetch(`/api/uploads/${encodeURIComponent(task.sessionId)}/complete`, {
        method: "POST",
      });
      if (!finRes.ok) {
        const errBody = await finRes.json().catch(() => ({}));
        throw new Error(errBody.error || "Could not finalize upload");
      }

      removeTaskRow(task);
      fetchFiles();
    } catch (err) {
      if (task.canceled) return;
      task.li.classList.add("error");
      task.stats.textContent = err.message || "Upload failed";
      if (task.sessionId) {
        fetch(`/api/uploads/${encodeURIComponent(task.sessionId)}`, { method: "DELETE" }).catch(() => {});
      }
    }
  }

  function sendChunk(task, blob, offset, startedAt) {
    return new Promise((resolve, reject) => {
      const xhr = new XMLHttpRequest();
      task.xhr = xhr;

      xhr.open("PATCH", `/api/uploads/${encodeURIComponent(task.sessionId)}`);
      xhr.setRequestHeader("X-Upload-Offset", String(offset));
      xhr.setRequestHeader("Content-Type", "application/octet-stream");

      xhr.upload.onprogress = (ev) => {
        if (!ev.lengthComputable) return;
        const sent = Math.min(offset + ev.loaded, task.file.size);
        const pct = task.file.size > 0 ? Math.min(100, (sent / task.file.size) * 100) : 100;
        const elapsedSec = Math.max(0.1, (performance.now() - startedAt) / 1000);
        const speed = sent / elapsedSec;

        task.fill.style.width = `${pct.toFixed(1)}%`;
        task.stats.textContent = `${Math.round(pct)}% · ${formatBytes(sent)} / ${formatBytes(task.file.size)} · ${formatBytes(speed)}/s`;
      };

      xhr.onload = () => {
        task.xhr = null;
        if (xhr.status >= 200 && xhr.status < 300) {
          try {
            const data = JSON.parse(xhr.responseText);
            resolve(data.offset);
          } catch {
            resolve(offset + blob.size);
          }
          return;
        }
        if (xhr.status === 409) {
          try {
            const data = JSON.parse(xhr.responseText);
            if (typeof data.offset === "number") {
              resolve(data.offset);
              return;
            }
          } catch {}
        }
        let msg = `Chunk error (${xhr.status})`;
        try {
          const data = JSON.parse(xhr.responseText);
          if (data.error) msg = data.error;
        } catch {}
        reject(new Error(msg));
      };

      xhr.onerror = () => {
        task.xhr = null;
        reject(new Error("Network error"));
      };

      xhr.onabort = () => {
        task.xhr = null;
        reject(new Error("Canceled"));
      };

      xhr.send(blob);
    });
  }

  function sleep(ms) {
    return new Promise((r) => setTimeout(r, ms));
  }

  // --- Drag & Drop with Folder Flattening ---

  function readAllDirectoryEntries(dirReader) {
    return new Promise((resolve, reject) => {
      const entries = [];
      function readBatch() {
        dirReader.readEntries(
          (batch) => {
            if (!batch.length) {
              resolve(entries);
              return;
            }
            entries.push(...batch);
            readBatch();
          },
          (err) => reject(err)
        );
      }
      readBatch();
    });
  }

  async function collectEntryFiles(entry, out) {
    if (!entry) return;
    if (entry.isFile) {
      await new Promise((resolve) => {
        entry.file(
          (f) => {
            out.push(f);
            resolve();
          },
          () => resolve()
        );
      });
    } else if (entry.isDirectory) {
      const reader = entry.createReader();
      try {
        const children = await readAllDirectoryEntries(reader);
        for (const child of children) {
          await collectEntryFiles(child, out);
        }
      } catch {
        // Ignore unreadable subfolder entries
      }
    }
  }

  async function extractDroppedFiles(dataTransfer) {
    const items = dataTransfer.items;
    if (items && items.length > 0 && typeof items[0].webkitGetAsEntry === "function") {
      const entries = [];
      const fallbackFiles = [];
      for (const item of items) {
        if (item.kind !== "file") continue;
        const entry = item.webkitGetAsEntry();
        if (entry) {
          entries.push(entry);
        } else {
          const f = item.getAsFile();
          if (f) fallbackFiles.push(f);
        }
      }
      const out = [...fallbackFiles];
      for (const entry of entries) {
        await collectEntryFiles(entry, out);
      }
      return out;
    }
    return Array.from(dataTransfer.files || []);
  }

  function setupInteractions() {
    el.dropzone.addEventListener("click", () => el.fileInput.click());
    el.dropzone.addEventListener("keydown", (e) => {
      if (e.key === "Enter" || e.key === " ") {
        e.preventDefault();
        el.fileInput.click();
      }
    });

    el.fileInput.addEventListener("change", () => {
      if (el.fileInput.files && el.fileInput.files.length > 0) {
        enqueueFiles(Array.from(el.fileInput.files));
        el.fileInput.value = "";
      }
    });

    // Expiry preset & custom controls
    el.expiryPresets.addEventListener("click", (e) => {
      const btn = e.target.closest(".preset-btn");
      if (!btn) return;
      setTTLMode(btn.dataset.ttl, btn.dataset.ttl === "custom");
    });

    el.customTtlValue.addEventListener("input", () => {
      const res = validateCustomTTL();
      if (res.valid) showError("");
    });

    el.customTtlUnit.addEventListener("change", () => {
      const res = validateCustomTTL();
      if (res.valid) showError("");
    });

    // Window-wide drag feedback
    let dragDepth = 0;
    window.addEventListener("dragenter", (e) => {
      if (!e.dataTransfer || !Array.from(e.dataTransfer.types).includes("Files")) return;
      e.preventDefault();
      dragDepth++;
      el.dropzone.classList.add("drag-over");
    });

    window.addEventListener("dragover", (e) => {
      if (!e.dataTransfer || !Array.from(e.dataTransfer.types).includes("Files")) return;
      e.preventDefault();
      e.dataTransfer.dropEffect = "copy";
    });

    window.addEventListener("dragleave", (e) => {
      if (!e.dataTransfer || !Array.from(e.dataTransfer.types).includes("Files")) return;
      dragDepth = Math.max(0, dragDepth - 1);
      if (dragDepth === 0) {
        el.dropzone.classList.remove("drag-over");
      }
    });

    window.addEventListener("drop", async (e) => {
      if (!e.dataTransfer || !Array.from(e.dataTransfer.types).includes("Files")) return;
      e.preventDefault();
      dragDepth = 0;
      el.dropzone.classList.remove("drag-over");
      const files = await extractDroppedFiles(e.dataTransfer);
      if (files.length > 0) {
        enqueueFiles(files);
      }
    });
  }

  // --- PIN Gate & Boot ---

  function showPinGate() {
    if (state.sse) {
      state.sse.close();
      state.sse = null;
    }
    el.app.classList.add("hidden");
    el.pinOverlay.classList.remove("hidden");
    el.pinInput.focus();
  }

  function showApp() {
    el.pinOverlay.classList.add("hidden");
    el.app.classList.remove("hidden");
    setupExpiryControls(state.config.default_retention_seconds);
    fetchFiles();
    connectSSE();

    if (!state.pollTimer) {
      state.pollTimer = setInterval(tickRelativeTimes, 15000);
    }
  }

  el.pinForm.addEventListener("submit", async (e) => {
    e.preventDefault();
    el.pinError.textContent = "";
    try {
      const res = await fetch("/api/auth", {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ pin: el.pinInput.value }),
      });
      if (!res.ok) {
        const data = await res.json().catch(() => ({}));
        el.pinError.textContent = data.error || "Incorrect PIN";
        el.pinInput.select();
        return;
      }
      el.pinInput.value = "";
      state.config.authenticated = true;
      showApp();
    } catch {
      el.pinError.textContent = "Connection error";
    }
  });

  async function init() {
    setupThemeControls();
    setupInteractions();
    try {
      const res = await fetch("/api/config", { cache: "no-store" });
      if (res.ok) {
        state.config = await res.json();
      }
    } catch {
      // Proceed with defaults
    }

    if (state.config.pin_required && !state.config.authenticated) {
      showPinGate();
    } else {
      showApp();
    }
  }

  init();
})();
