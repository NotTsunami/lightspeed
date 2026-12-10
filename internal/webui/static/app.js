// Config editor: loads the config into the form and saves it back. Fields bind
// through data-path (a dot path into the config) and data-type
// (int|float|lines) in index.html.

const statusEl = document.getElementById("status");
const saveBtn = document.getElementById("save");
const reloadBtn = document.getElementById("reload");

function inputs() {
  return Array.from(document.querySelectorAll("[data-path]"));
}

function getPath(obj, path) {
  return path.split(".").reduce((o, k) => (o == null ? undefined : o[k]), obj);
}

function setPath(obj, path, value) {
  const keys = path.split(".");
  const last = keys.pop();
  const target = keys.reduce((o, k) => (o[k] = o[k] || {}), obj);
  target[last] = value;
}

function setStatus(msg, kind = "muted") {
  statusEl.textContent = msg;
  statusEl.className = "status " + kind;
}

// Populate form fields from a config object.
function populate(cfg) {
  for (const el of inputs()) {
    const val = getPath(cfg, el.dataset.path);
    const type = el.dataset.type;
    if (el.type === "checkbox") {
      el.checked = Boolean(val);
    } else if (type === "lines") {
      el.value = Array.isArray(val) ? val.join("\n") : "";
    } else {
      el.value = val == null ? "" : val;
    }
  }
  syncSliders();
  renderCustomCommands((cfg.Commands && cfg.Commands.Custom) || []);
  applyCommandToggles((cfg.Commands && cfg.Commands.Disabled) || []);
  applyFilterPresets((cfg.Filters && cfg.Filters.Presets) || []);
}

// Show each slider's value next to it; data-fmt="percent" shows 0.5 as "50%".
function syncSliders() {
  for (const el of document.querySelectorAll('input[type="range"]')) {
    const out = el.parentElement.querySelector(".slider-val");
    if (!out) continue;
    const v = Number(el.value || 0);
    out.textContent = el.dataset.fmt === "percent" ? Math.round(v * 100) + "%" : v.toFixed(2);
  }
}
document.addEventListener("input", (e) => {
  if (e.target.matches('input[type="range"]')) syncSliders();
});

// ── Filter presets ──────────────────────────────────────────
// Names must match config.FilterPresets; the server rejects unknown ones.
const FILTER_PRESETS = [
  ["profanity", "Profanity", "Built-in list of common profanity (evasion-resistant)."],
  ["ascii_spam", "ASCII / symbol spam", "Messages that are mostly symbols or ASCII art."],
  ["caps_spam", "Excessive caps", "Messages that are mostly capital letters (shouting)."],
  ["repeated_chars", "Repeated characters", "Long runs of one repeated character (floods)."],
  ["link_spam", "Links", "Messages containing URLs."],
];

const presetsEl = document.getElementById("filter-presets");

// Render the preset checkboxes. Built from DOM nodes, never innerHTML.
function applyFilterPresets(enabled) {
  const on = new Set(enabled);
  presetsEl.textContent = "";
  for (const [name, label, desc] of FILTER_PRESETS) {
    const wrap = document.createElement("div");
    wrap.className = "module";
    const tid = "preset-" + name;

    const toggle = document.createElement("div");
    toggle.className = "toggle";
    const box = document.createElement("input");
    box.type = "checkbox";
    box.id = tid;
    box.dataset.preset = name;
    box.checked = on.has(name);
    const lab = document.createElement("label");
    lab.htmlFor = tid;
    lab.textContent = label;
    toggle.append(box, lab);

    const p = document.createElement("p");
    p.className = "module-desc";
    p.textContent = desc;

    wrap.append(toggle, p);
    presetsEl.appendChild(wrap);
  }
}

// The checked presets, in display order.
function collectFilterPresets() {
  return FILTER_PRESETS.map(([name]) => name).filter(
    (name) => presetsEl.querySelector(`[data-preset="${name}"]`)?.checked,
  );
}

// ── Built-in command toggles ────────────────────────────────
// Loaded from /api/commands: [{name, aliases, description}]. Toggles show
// enabled; the config stores the disabled names.
let BUILTIN_COMMANDS = [];

const builtinEl = document.getElementById("builtin-commands");
const commandsCountEl = document.getElementById("commands-count");

// Render a toggle per built-in command. Built from DOM nodes, never innerHTML.
function applyCommandToggles(disabled) {
  const off = new Set(disabled);
  builtinEl.textContent = "";
  for (const { name, aliases: rawAliases, description: desc } of BUILTIN_COMMANDS) {
    const aliases = rawAliases || [];
    const wrap = document.createElement("div");
    wrap.className = "module";
    const tid = "cmd-enabled-" + name;

    const toggle = document.createElement("div");
    toggle.className = "toggle";
    const box = document.createElement("input");
    box.type = "checkbox";
    box.id = tid;
    box.dataset.command = name;
    box.checked = !off.has(name);
    box.addEventListener("change", updateCommandsCount);
    const lab = document.createElement("label");
    lab.htmlFor = tid;
    lab.textContent = name + (aliases.length ? " · " + aliases.join(" · ") : "");
    toggle.append(box, lab);

    const p = document.createElement("p");
    p.className = "module-desc";
    p.textContent = desc;

    wrap.append(toggle, p);
    builtinEl.appendChild(wrap);
  }
  updateCommandsCount();
}

// Show the disabled count in the collapsed summary.
function updateCommandsCount() {
  const n = collectDisabledCommands().length;
  commandsCountEl.textContent = n ? n + " disabled" : "all on";
}

// The unchecked commands, in display order.
function collectDisabledCommands() {
  return BUILTIN_COMMANDS.map(({ name }) => name).filter(
    (name) => !builtinEl.querySelector(`[data-command="${name}"]`)?.checked,
  );
}

// ── Custom commands ─────────────────────────────────────────
const customList = document.getElementById("custom-list");
const customEmpty = document.getElementById("custom-empty");
const addCustomBtn = document.getElementById("add-custom");
let rowSeq = 0;

// Build one command row. Values go through DOM properties, never innerHTML, so
// a stored response can't inject markup.
function customRow(cmd = {}) {
  const row = document.createElement("div");
  row.className = "cmd";
  const tid = "cmd-modonly-" + rowSeq++;
  row.innerHTML =
    '<div class="cmd-head">' +
    '<div class="field"><label>Command <span class="hint">(without prefix)</span></label>' +
    '<input type="text" class="cmd-name" autocomplete="off" placeholder="discord" /></div>' +
    '<button type="button" class="cmd-remove" title="Remove command">Remove</button>' +
    "</div>" +
    '<div class="field" style="margin-top:15px"><label>Response</label>' +
    '<textarea class="cmd-response" placeholder="Join the Discord: https://discord.gg/…"></textarea></div>' +
    '<div class="cmd-meta">' +
    '<div class="field"><label>Cooldown <span class="hint">(s)</span></label>' +
    '<input type="number" class="cmd-cooldown" min="0" placeholder="0" /></div>' +
    '<div class="toggle"><input type="checkbox" class="cmd-modonly" id="' + tid + '" />' +
    '<label for="' + tid + '">Mod only</label></div>' +
    "</div>";
  row.querySelector(".cmd-name").value = cmd.Name || "";
  row.querySelector(".cmd-response").value = cmd.Response || "";
  row.querySelector(".cmd-cooldown").value = cmd.CooldownSeconds || 0;
  row.querySelector(".cmd-modonly").checked = Boolean(cmd.ModOnly);
  row.querySelector(".cmd-remove").addEventListener("click", () => {
    row.remove();
    refreshCustomEmpty();
  });
  return row;
}

function refreshCustomEmpty() {
  customEmpty.style.display = customList.children.length ? "none" : "";
}

function renderCustomCommands(list) {
  customList.textContent = "";
  for (const cmd of list) customList.appendChild(customRow(cmd));
  refreshCustomEmpty();
}

// Read the rows back, dropping fully blank ones (an unused "Add command").
function collectCustomCommands() {
  const out = [];
  for (const row of customList.children) {
    const name = row.querySelector(".cmd-name").value.trim();
    const response = row.querySelector(".cmd-response").value;
    if (name === "" && response.trim() === "") continue;
    let cooldown = parseInt(row.querySelector(".cmd-cooldown").value, 10);
    if (Number.isNaN(cooldown) || cooldown < 0) cooldown = 0;
    out.push({
      Name: name,
      Response: response,
      CooldownSeconds: cooldown,
      ModOnly: row.querySelector(".cmd-modonly").checked,
    });
  }
  return out;
}

addCustomBtn.addEventListener("click", () => {
  customList.appendChild(customRow());
  refreshCustomEmpty();
});

// Build a config object from the form.
function collect() {
  const cfg = {};
  for (const el of inputs()) {
    const type = el.dataset.type;
    let val;
    if (el.type === "checkbox") {
      val = el.checked;
    } else if (type === "int") {
      val = parseInt(el.value, 10);
      if (Number.isNaN(val)) val = 0;
    } else if (type === "float") {
      val = parseFloat(el.value);
      if (Number.isNaN(val)) val = 0;
    } else if (type === "lines") {
      val = el.value
        .split("\n")
        .map((s) => s.trim())
        .filter((s) => s.length > 0);
    } else {
      val = el.value;
    }
    setPath(cfg, el.dataset.path, val);
  }
  // The server saves these lists as sent: an empty array clears them.
  setPath(cfg, "Commands.Custom", collectCustomCommands());
  setPath(cfg, "Commands.Disabled", collectDisabledCommands());
  setPath(cfg, "Filters.Presets", collectFilterPresets());
  return cfg;
}

async function load() {
  setStatus("Loading…", "muted");
  // Nothing may be saved until the config on disk has loaded: saving an empty
  // form would replace it.
  saveBtn.disabled = true;
  try {
    const [res, cmdRes] = await Promise.all([fetch("/api/config"), fetch("/api/commands")]);
    if (!res.ok) {
      const body = await res.json().catch(() => ({}));
      throw new Error(body.error || `HTTP ${res.status}`);
    }
    if (!cmdRes.ok) throw new Error(`HTTP ${cmdRes.status} loading commands`);
    BUILTIN_COMMANDS = await cmdRes.json();
    const cfg = await res.json();
    populate(cfg);
    saveBtn.disabled = false;
    setStatus("Loaded current configuration.", "muted");
  } catch (err) {
    setStatus("Failed to load config: " + err.message, "err");
  }
}

async function save() {
  saveBtn.disabled = true;
  setStatus("Saving…", "muted");
  try {
    const res = await fetch("/api/config", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(collect()),
    });
    const body = await res.json().catch(() => ({}));
    if (!res.ok) {
      throw new Error(body.error || `HTTP ${res.status}`);
    }
    setStatus("Saved. Restart the bot to apply changes.", "ok");
  } catch (err) {
    setStatus("Save failed: " + err.message, "err");
  } finally {
    saveBtn.disabled = false;
  }
}

saveBtn.addEventListener("click", save);
reloadBtn.addEventListener("click", load);
load();
