// sqllm demo page: reads /api/info, posts questions to /api/ask and draws
// the streamed steps, SQL and answer. No libraries, no other origins.
"use strict";

(function () {
  const $ = (id) => document.getElementById(id);
  const el = {
    info: $("info"),
    providersNote: $("providers-note"),
    examples: $("examples"),
    form: $("ask-form"),
    question: $("question"),
    askButton: $("ask-button"),
    run: $("run"),
    runQuestion: $("run-question"),
    status: $("status"),
    steps: $("steps"),
    error: $("error"),
    sqlBlock: $("sql-block"),
    sql: $("sql"),
    repaired: $("repaired"),
    copy: $("copy-sql"),
    answerBlock: $("answer-block"),
    recorded: $("recorded"),
    answer: $("answer"),
    toggle: $("view-toggle"),
    truncated: $("truncated"),
    stats: $("stats"),
    usage: $("usage"),
  };

  const SVG = "http://www.w3.org/2000/svg";
  const fmtInt = new Intl.NumberFormat("en-US");
  let totalTables = 0;
  let providerLabels = {}; // profile name -> short provider label
  let controller = null;
  let state = null; // the current run's result, for redraws
  let lastStepAt = 0; // when the latest real step arrived, for the wait timer
  let tick = 0; // interval that updates the wait timer

  // ---------- info ----------

  async function loadInfo() {
    try {
      const res = await fetch("/api/info", { headers: { Accept: "application/json" } });
      if (!res.ok) throw new Error("status " + res.status);
      const info = await res.json();
      totalTables = info.tables || 0;
      const parts = [];
      if (info.database) parts.push("Database: " + info.database);
      if (totalTables) parts.push(fmtInt.format(totalTables) + " tables");
      const providers = info.providers || [];
      providerLabels = {};
      for (const p of providers) providerLabels[p.name] = p.label;
      if (providers.length > 1) {
        el.info.title = providers.map((p) => p.model + " via " + p.label).join("\n");
      } else if (info.model) {
        parts.push("Model: " + info.model);
      }
      el.info.textContent = parts.join("  ·  ");
      showProvidersNote(info.replay ? [] : providers);
      renderExamples(info.examples || []);
    } catch (e) {
      el.info.textContent = "Could not load the database details.";
      renderExamples([]);
    }
  }

  // showProvidersNote tells visitors which outside companies see their
  // questions.
  function showProvidersNote(providers) {
    const labels = [];
    for (const p of providers) {
      if (p.label && labels.indexOf(p.label) < 0) labels.push(p.label);
    }
    el.providersNote.hidden = !labels.length;
    if (!labels.length) return;
    const list = labels.length === 1 ? labels[0]
      : labels.slice(0, -1).join(", ") + " and " + labels[labels.length - 1];
    el.providersNote.textContent = "Your questions are sent to third-party model " +
      (labels.length === 1 ? "provider " : "providers ") + list + " to be answered. Please do not type personal details.";
  }

  function renderExamples(list) {
    el.examples.textContent = "";
    if (!list.length) {
      const li = document.createElement("li");
      li.className = "examples-empty";
      li.textContent = "No example questions are set for this database.";
      el.examples.appendChild(li);
      return;
    }
    for (const q of list) {
      const li = document.createElement("li");
      const b = document.createElement("button");
      b.type = "button";
      b.className = "example";
      b.textContent = q;
      b.addEventListener("click", () => {
        el.question.value = q;
        ask(q);
      });
      li.appendChild(b);
      el.examples.appendChild(li);
    }
  }

  // ---------- asking ----------

  el.form.addEventListener("submit", (ev) => {
    ev.preventDefault();
    const q = el.question.value.trim();
    if (!q) {
      el.question.focus();
      return;
    }
    ask(q);
  });

  el.question.addEventListener("keydown", (ev) => {
    if (ev.key === "Enter" && !ev.shiftKey && !ev.isComposing) {
      ev.preventDefault();
      el.form.requestSubmit();
    }
  });

  window.addEventListener("pagehide", () => {
    if (controller) controller.abort();
  });

  function setBusy(busy) {
    el.askButton.disabled = busy;
    for (const b of el.examples.querySelectorAll("button")) b.disabled = busy;
  }

  async function ask(question) {
    if (controller) controller.abort();
    const ctrl = new AbortController();
    controller = ctrl;
    resetRun(question);
    setBusy(true);
    const started = performance.now();
    clearInterval(tick);
    tick = setInterval(updatePending, 1000);
    let sawEnd = false;
    try {
      const res = await fetch("/api/ask", {
        method: "POST",
        headers: { "Content-Type": "application/json", Accept: "text/event-stream" },
        body: JSON.stringify({ question }),
        signal: ctrl.signal,
      });
      const type = res.headers.get("Content-Type") || "";
      if (!res.body || type.indexOf("text/event-stream") !== 0) {
        throw new Error("unexpected response " + res.status);
      }
      await readStream(res.body, (type, data) => {
        if (type === "done" || type === "error") sawEnd = true;
        handleEvent(type, data);
      });
      if (!sawEnd) {
        showError({ kind: "network", message: "The answer stopped before it finished. Please try again." });
      }
    } catch (e) {
      if (ctrl.signal.aborted) return;
      showError({ kind: "network", message: "Could not reach the server. Check the connection and try again." });
    } finally {
      if (controller === ctrl) {
        controller = null;
        clearInterval(tick);
        setBusy(false);
        clearPending();
        if (/…$/.test(el.status.textContent)) {
          el.status.textContent = "Finished in " + ((performance.now() - started) / 1000).toFixed(1) + " s";
        }
      }
    }
  }

  // readStream parses server-sent events from a fetch body: blocks split by
  // a blank line, with "event:" and "data:" fields.
  async function readStream(body, onEvent) {
    const reader = body.getReader();
    const decoder = new TextDecoder();
    let buf = "";
    for (;;) {
      const { value, done } = await reader.read();
      if (done) break;
      buf += decoder.decode(value, { stream: true }).replace(/\r\n?/g, "\n");
      let cut;
      while ((cut = buf.indexOf("\n\n")) >= 0) {
        const block = buf.slice(0, cut);
        buf = buf.slice(cut + 2);
        let type = "message";
        const data = [];
        for (const line of block.split("\n")) {
          if (line.startsWith("event:")) type = line.slice(6).trim();
          else if (line.startsWith("data:")) data.push(line.slice(5).replace(/^ /, ""));
        }
        if (!data.length) continue;
        let parsed;
        try {
          parsed = JSON.parse(data.join("\n"));
        } catch (e) {
          continue;
        }
        onEvent(type, parsed);
      }
    }
  }

  function resetRun(question) {
    state = { result: null, present: null, view: "chart", recorded: false };
    lastStepAt = performance.now();
    el.recorded.hidden = true;
    el.run.hidden = false;
    el.runQuestion.textContent = question;
    el.status.textContent = "Working…";
    el.steps.textContent = "";
    el.error.hidden = true;
    el.error.textContent = "";
    el.sqlBlock.hidden = true;
    el.sql.textContent = "";
    el.repaired.hidden = true;
    el.copy.textContent = "Copy";
    el.answerBlock.hidden = true;
    el.answer.textContent = "";
    el.toggle.hidden = true;
    el.truncated.hidden = true;
    el.stats.hidden = true;
    el.stats.textContent = "";
    el.usage.hidden = true;
    el.usage.textContent = "";
    addPending("Reading the question and choosing a starting set of tables…");
  }

  // ---------- events ----------

  function handleEvent(type, d) {
    switch (type) {
      case "context":
        clearPending();
        addContextStep(d);
        lastStepAt = performance.now();
        addPending("Thinking…");
        break;
      case "tool":
        clearPending();
        addToolStep(d);
        lastStepAt = performance.now();
        addPending("Thinking…");
        break;
      case "status":
        addStatusStep(d);
        break;
      case "sql":
        clearPending();
        el.sql.textContent = d.sql || "";
        el.repaired.hidden = !d.repaired;
        el.sqlBlock.hidden = false;
        el.status.textContent = "Running the query…";
        break;
      case "result":
        state.result = d;
        break;
      case "present":
        state.present = d;
        showAnswer();
        break;
      case "error":
        clearPending();
        showError(d);
        break;
      case "done":
        clearPending();
        showStats(d);
        break;
    }
  }

  function stepItem(n) {
    const li = document.createElement("li");
    li.className = "step";
    const num = document.createElement("span");
    num.className = "step-n";
    num.textContent = n;
    num.setAttribute("aria-hidden", "true");
    li.appendChild(num);
    const main = document.createElement("div");
    main.className = "step-main";
    li.appendChild(main);
    return { li, main };
  }

  function stepCount() {
    return el.steps.querySelectorAll(".step:not(.is-pending):not(.is-status)").length + 1;
  }

  // addPending shows a waiting line with the seconds since the latest step,
  // so a long wait is visibly alive.
  function addPending(text) {
    const { li, main } = stepItem("");
    li.classList.add("is-pending");
    li.setAttribute("aria-hidden", "true");
    const s = document.createElement("span");
    s.className = "step-summary";
    s.textContent = text;
    main.appendChild(s);
    const ms = document.createElement("span");
    ms.className = "step-ms";
    li.appendChild(ms);
    el.steps.appendChild(li);
    updatePending();
  }

  function updatePending() {
    const secs = Math.floor((performance.now() - lastStepAt) / 1000);
    for (const p of el.steps.querySelectorAll(".is-pending .step-ms")) {
      p.textContent = secs >= 1 ? secs + " s" : "";
    }
  }

  function pendingText() {
    const p = el.steps.querySelector(".is-pending .step-summary");
    return p ? p.textContent : "";
  }

  function clearPending() {
    for (const p of el.steps.querySelectorAll(".is-pending")) p.remove();
  }

  // addStatusStep shows a note about the run as a muted, unnumbered line.
  // A retry note replaces the one before it instead of piling up.
  function addStatusStep(d) {
    const waiting = pendingText();
    clearPending();
    const last = el.steps.lastElementChild;
    if (d.kind === "retrying" && last && last.classList.contains("is-retrying")) {
      last.querySelector(".step-summary").textContent = d.message || "";
    } else {
      const { li, main } = stepItem("");
      li.classList.add("is-status");
      if (d.kind === "retrying") li.classList.add("is-retrying");
      const s = document.createElement("span");
      s.className = "step-summary";
      s.textContent = d.message || "";
      main.appendChild(s);
      li.appendChild(document.createElement("span"));
      el.steps.appendChild(li);
    }
    if (d.kind === "fallback") {
      state.recorded = true;
      lastStepAt = performance.now();
      el.status.textContent = "Playing a recorded answer…";
    }
    if (d.kind === "switching") {
      // The steps so far belong to a provider that gave up: dim them.
      for (const s of el.steps.querySelectorAll(".step:not(.is-status)")) s.classList.add("is-superseded");
      lastStepAt = performance.now();
      el.status.textContent = "Trying another model provider…";
    }
    if (waiting) addPending(waiting);
  }

  function addContextStep(d) {
    const { li, main } = stepItem(stepCount());
    const n = (d.tables || []).length;
    const s = document.createElement("span");
    s.className = "step-summary";
    if (d.mode === "whole") {
      s.textContent = "Started with all " + fmtInt.format(totalTables || n) + " tables";
    } else if (totalTables) {
      s.textContent = "Started with " + fmtInt.format(n) + " of " + fmtInt.format(totalTables) + " tables";
    } else {
      s.textContent = "Started with " + fmtInt.format(n) + " tables";
    }
    main.appendChild(s);
    if (n) {
      const shown = d.tables.slice(0, 4).join(", ");
      const more = n > 4 ? " and " + (n - 4) + " more" : "";
      const t = document.createElement("span");
      t.className = "step-input";
      t.textContent = shown + more;
      t.title = d.tables.join(", ");
      main.appendChild(t);
    }
    li.appendChild(document.createElement("span"));
    el.steps.appendChild(li);
  }

  function addToolStep(d) {
    const { li, main } = stepItem(stepCount());
    if (d.error) li.classList.add("is-error");
    const name = document.createElement("span");
    name.className = "step-name";
    name.textContent = d.name || "tool";
    main.appendChild(name);
    if (d.input) {
      const input = document.createElement("span");
      input.className = "step-input";
      input.textContent = d.input;
      input.title = d.input;
      main.appendChild(input);
    }
    const sum = document.createElement("span");
    sum.className = "step-summary";
    if (d.error) {
      const flag = document.createElement("span");
      flag.className = "step-flag";
      flag.textContent = "Error: ";
      sum.appendChild(flag);
    }
    sum.appendChild(document.createTextNode(d.summary || ""));
    main.appendChild(sum);
    const ms = document.createElement("span");
    ms.className = "step-ms";
    ms.textContent = formatMs(d.ms || 0);
    li.appendChild(ms);
    el.steps.appendChild(li);
  }

  function formatMs(ms) {
    return ms >= 1000 ? (ms / 1000).toFixed(1) + " s" : ms + " ms";
  }

  const errorText = {
    limit: "Too many questions right now, try again in a bit.",
    budget: "Today's demo budget is used up. Try the recorded examples.",
  };

  // Errors that get a short bold title above the server's message.
  const errorTitle = {
    busy: "No live answer",
    timeout: "The question took too long",
  };

  function showError(d) {
    const msg = errorText[d.kind] || d.message || "Something went wrong. Please try again.";
    el.error.textContent = "";
    if (errorTitle[d.kind]) {
      const title = document.createElement("strong");
      title.className = "error-title";
      title.textContent = errorTitle[d.kind];
      el.error.appendChild(title);
    }
    el.error.appendChild(document.createTextNode(msg));
    el.error.hidden = false;
    el.status.textContent = "Stopped";
  }

  function showStats(d) {
    const parts = [];
    if (d.model) {
      const label = providerLabels[d.provider] || d.provider;
      const by = (state.recorded ? "Recorded answer by " : "Answered by ") + d.model;
      parts.push(label ? by + " via " + label : by);
    }
    parts.push(plural(d.turns || 0, "turn"));
    parts.push(plural(d.tool_calls || 0, "tool call"));
    parts.push(((d.latency_ms || 0) / 1000).toFixed(1) + " s");
    el.stats.textContent = parts.join("  ·  ");
    el.stats.hidden = false;
    showUsage(d);
    if (el.error.hidden) el.status.textContent = "Done";
  }

  // showUsage lists the tokens of every model call made for the question
  // (providers that gave up included) and what they cost.
  function showUsage(d) {
    const input = d.input_tokens || 0;
    const output = d.output_tokens || 0;
    if (!input && !output) return;
    const cached = d.cached_input_tokens || 0;
    const parts = [
      plural(input, "input token") + (cached ? " (" + fmtInt.format(cached) + " cached)" : ""),
      plural(output, "output token"),
    ];
    const paid = d.cost_usd || 0;
    const list = d.list_cost_usd;
    if (paid === 0 && typeof list === "number") {
      parts.push("$0 on free tiers, about " + formatCost(list) + " at list price (" +
        formatCost(list * 1000) + " per 1,000 questions like this)");
    } else {
      parts.push(formatCost(paid));
    }
    el.usage.textContent = parts.join("  ·  ");
    el.usage.hidden = false;
  }

  function plural(n, word) {
    return fmtInt.format(n) + " " + word + (n === 1 ? "" : "s");
  }

  function formatCost(usd) {
    if (usd === 0) return "$0";
    if (usd < 0.0001) return "under $0.0001";
    return "$" + (usd < 1 ? usd.toFixed(4) : usd.toFixed(2));
  }

  // ---------- copy ----------

  el.copy.addEventListener("click", async () => {
    const text = el.sql.textContent;
    try {
      await navigator.clipboard.writeText(text);
      el.copy.textContent = "Copied";
    } catch (e) {
      const range = document.createRange();
      range.selectNodeContents(el.sql);
      const sel = window.getSelection();
      sel.removeAllRanges();
      sel.addRange(range);
      el.copy.textContent = "Selected, press Ctrl+C";
    }
    setTimeout(() => { el.copy.textContent = "Copy"; }, 2000);
  });

  // ---------- answer ----------

  el.toggle.addEventListener("click", () => {
    state.view = state.view === "chart" ? "table" : "chart";
    drawAnswer();
  });

  let resizeTimer = 0;
  let lastWidth = 0;
  window.addEventListener("resize", () => {
    clearTimeout(resizeTimer);
    resizeTimer = setTimeout(() => {
      const w = el.answer.clientWidth;
      if (state && state.view === "chart" && w !== lastWidth) drawAnswer();
    }, 150);
  });

  function showAnswer() {
    if (!state.result) return;
    el.answerBlock.hidden = false;
    el.recorded.hidden = !state.recorded;
    const kind = state.present && state.present.kind;
    el.toggle.hidden = !(kind === "bar" || kind === "line");
    el.truncated.hidden = !state.result.truncated;
    drawAnswer();
  }

  function drawAnswer() {
    const r = state.result;
    const p = state.present || { kind: "table" };
    el.answer.textContent = "";
    lastWidth = el.answer.clientWidth;
    const chartKind = p.kind === "bar" || p.kind === "line";
    el.toggle.textContent = state.view === "chart" ? "Show table" : "Show chart";
    el.toggle.setAttribute("aria-pressed", String(state.view === "table"));
    if (p.kind === "number") {
      drawNumber(r, p);
    } else if (chartKind && state.view === "chart") {
      const pts = chartPoints(r, p);
      if (!pts) return drawTable(r);
      if (p.kind === "bar") drawBar(pts, p);
      else drawLine(pts, p);
    } else {
      drawTable(r);
    }
  }

  function drawNumber(r, p) {
    const raw = (r.rows[0] || [])[p.value] ?? "";
    const v = document.createElement("div");
    v.className = "number-value";
    v.textContent = formatValue(raw);
    const l = document.createElement("div");
    l.className = "number-label";
    l.textContent = p.value_column || r.columns[p.value] || "";
    el.answer.append(v, l);
  }

  function formatValue(s) {
    const t = String(s).trim();
    if (/^-?\d+(\.\d+)?$/.test(t)) {
      const n = Number(t);
      if (Number.isFinite(n)) {
        if (Number.isInteger(n)) return fmtInt.format(n);
        return n.toLocaleString("en-US", { maximumFractionDigits: 4 });
      }
    }
    return t === "" ? "(empty)" : t;
  }

  function drawTable(r) {
    const wrap = document.createElement("div");
    wrap.className = "table-wrap";
    wrap.tabIndex = 0;
    wrap.setAttribute("role", "region");
    wrap.setAttribute("aria-label", "Result table");
    const table = document.createElement("table");
    const numeric = r.columns.map((_, i) => r.rows.length > 0 && r.rows.every((row) => isNum(row[i])));
    const thead = document.createElement("thead");
    const hr = document.createElement("tr");
    r.columns.forEach((c, i) => {
      const th = document.createElement("th");
      th.scope = "col";
      th.textContent = c;
      if (numeric[i]) th.className = "num";
      hr.appendChild(th);
    });
    thead.appendChild(hr);
    const tbody = document.createElement("tbody");
    for (const row of r.rows) {
      const tr = document.createElement("tr");
      r.columns.forEach((_, i) => {
        const td = document.createElement("td");
        td.textContent = row[i] ?? "";
        if (numeric[i]) td.className = "num";
        tr.appendChild(td);
      });
      tbody.appendChild(tr);
    }
    if (!r.rows.length) {
      const tr = document.createElement("tr");
      const td = document.createElement("td");
      td.colSpan = Math.max(1, r.columns.length);
      td.textContent = "No rows.";
      tr.appendChild(td);
      tbody.appendChild(tr);
    }
    table.append(thead, tbody);
    wrap.appendChild(table);
    el.answer.appendChild(wrap);
  }

  function isNum(s) {
    return s != null && String(s).trim() !== "" && Number.isFinite(Number(s));
  }

  // chartPoints returns [{label, value}] for bar and line, or null.
  function chartPoints(r, p) {
    const pts = [];
    for (const row of r.rows) {
      const v = Number(row[p.value]);
      if (!Number.isFinite(v)) return null;
      pts.push({ label: String(row[p.label] ?? ""), value: v });
    }
    if (p.kind === "line" && pts.length > 1 && pts[0].label > pts[pts.length - 1].label) pts.reverse();
    return pts.length ? pts : null;
  }

  function svgEl(name, attrs, text) {
    const n = document.createElementNS(SVG, name);
    for (const k in attrs) n.setAttribute(k, attrs[k]);
    if (text != null) n.textContent = text;
    return n;
  }

  // niceTicks returns about count round tick values covering [lo, hi].
  function niceTicks(lo, hi, count) {
    if (lo === hi) hi = lo + 1;
    const raw = (hi - lo) / count;
    const mag = Math.pow(10, Math.floor(Math.log10(raw)));
    const norm = raw / mag;
    const step = (norm >= 5 ? 10 : norm >= 2 ? 5 : norm >= 1 ? 2 : 1) * mag;
    const start = Math.floor(lo / step) * step;
    const end = Math.ceil(hi / step) * step;
    const ticks = [];
    for (let v = start; v <= end + step / 2; v += step) ticks.push(Number(v.toPrecision(12)));
    return ticks;
  }

  function shortNum(v) {
    const a = Math.abs(v);
    if (a >= 1e9) return (v / 1e9).toFixed(a >= 1e10 ? 0 : 1).replace(/\.0$/, "") + "B";
    if (a >= 1e6) return (v / 1e6).toFixed(a >= 1e7 ? 0 : 1).replace(/\.0$/, "") + "M";
    if (a >= 1e4) return (v / 1e3).toFixed(a >= 1e5 ? 0 : 1).replace(/\.0$/, "") + "k";
    return v.toLocaleString("en-US", { maximumFractionDigits: 2 });
  }

  function clip(s, max) {
    return s.length > max ? s.slice(0, max - 1) + "…" : s;
  }

  function chartTitle(svg, text) {
    svg.setAttribute("role", "img");
    svg.setAttribute("aria-label", text);
    svg.appendChild(svgEl("title", {}, text));
  }

  // drawBar draws horizontal bars: labels on the left, a value axis below.
  function drawBar(pts, p) {
    const W = Math.max(300, el.answer.clientWidth || 600);
    const font = 13;
    const rowH = 28;
    const narrow = W < 480;
    const maxLabel = narrow ? 14 : 24;
    const longest = Math.max(...pts.map((d) => clip(d.label, maxLabel).length));
    const left = Math.min(W * 0.42, longest * font * 0.6 + 12);
    const right = 48;
    const top = 8;
    const plotH = pts.length * rowH;
    const H = top + plotH + 48;
    const lo = Math.min(0, ...pts.map((d) => d.value));
    const hi = Math.max(0, ...pts.map((d) => d.value));
    const ticks = niceTicks(lo, hi, narrow ? 3 : 5);
    const d0 = ticks[0];
    const d1 = ticks[ticks.length - 1];
    const plotW = W - left - right;
    const x = (v) => left + ((v - d0) / (d1 - d0)) * plotW;

    const svg = svgEl("svg", { class: "chart", viewBox: "0 0 " + W + " " + H, width: W, height: H });
    chartTitle(svg, "Bar chart of " + (p.value_column || "value") + " by " + (p.label_column || "label") + ", " + pts.length + " bars");

    for (const t of ticks) {
      const tx = x(t);
      svg.appendChild(svgEl("line", { class: "grid", x1: tx, x2: tx, y1: top, y2: top + plotH }));
      svg.appendChild(svgEl("text", { x: tx, y: top + plotH + 18, "text-anchor": "middle", "font-size": 12 }, shortNum(t)));
    }
    const zero = x(0);
    svg.appendChild(svgEl("line", { class: "axis", x1: zero, x2: zero, y1: top, y2: top + plotH }));
    svg.appendChild(svgEl("line", { class: "axis", x1: left, x2: left + plotW, y1: top + plotH, y2: top + plotH }));

    pts.forEach((d, i) => {
      const y = top + i * rowH;
      const bx = Math.min(x(d.value), zero);
      const bw = Math.max(1, Math.abs(x(d.value) - zero));
      const bar = svgEl("rect", { class: "bar", x: bx, y: y + 5, width: bw, height: rowH - 10, rx: 2 });
      bar.appendChild(svgEl("title", {}, d.label + ": " + d.value.toLocaleString("en-US")));
      svg.appendChild(bar);
      const label = svgEl("text", { x: left - 8, y: y + rowH / 2 + 4, "text-anchor": "end", "font-size": font }, clip(d.label, maxLabel));
      if (d.label.length > maxLabel) label.appendChild(svgEl("title", {}, d.label));
      svg.appendChild(label);
      const vx = d.value >= 0 ? x(d.value) + 6 : x(d.value) - 6;
      svg.appendChild(svgEl("text", {
        class: "value", x: vx, y: y + rowH / 2 + 4, "text-anchor": d.value >= 0 ? "start" : "end", "font-size": 12,
      }, shortNum(d.value)));
    });

    svg.appendChild(svgEl("text", {
      class: "axis-title", x: left + plotW / 2, y: H - 6, "text-anchor": "middle", "font-size": 12,
    }, p.value_column || ""));
    el.answer.appendChild(svg);
  }

  // drawLine draws one series over ordered labels (years or dates).
  function drawLine(pts, p) {
    const W = Math.max(300, el.answer.clientWidth || 600);
    const narrow = W < 480;
    const H = narrow ? 240 : 300;
    const left = 52;
    const right = 16;
    const top = 16;
    const bottom = 52;
    const plotW = W - left - right;
    const plotH = H - top - bottom;
    const vals = pts.map((d) => d.value);
    let lo = Math.min(...vals);
    let hi = Math.max(...vals);
    if (lo > 0 && lo / Math.max(hi, 1) < 0.5) lo = 0; // keep zero when it fits
    const ticks = niceTicks(lo, hi, 4);
    const d0 = ticks[0];
    const d1 = ticks[ticks.length - 1];
    const n = pts.length;
    const x = (i) => left + (n === 1 ? plotW / 2 : (i / (n - 1)) * plotW);
    const y = (v) => top + plotH - ((v - d0) / (d1 - d0)) * plotH;

    const svg = svgEl("svg", { class: "chart", viewBox: "0 0 " + W + " " + H, width: W, height: H });
    chartTitle(svg, "Line chart of " + (p.value_column || "value") + " by " + (p.label_column || "label") + ", " + n + " points from " + pts[0].label + " to " + pts[n - 1].label);

    for (const t of ticks) {
      const ty = y(t);
      svg.appendChild(svgEl("line", { class: "grid", x1: left, x2: left + plotW, y1: ty, y2: ty }));
      svg.appendChild(svgEl("text", { x: left - 8, y: ty + 4, "text-anchor": "end", "font-size": 12 }, shortNum(t)));
    }
    svg.appendChild(svgEl("line", { class: "axis", x1: left, x2: left, y1: top, y2: top + plotH }));
    svg.appendChild(svgEl("line", { class: "axis", x1: left, x2: left + plotW, y1: top + plotH, y2: top + plotH }));

    const longest = Math.max(...pts.map((d) => d.label.length));
    const slots = Math.max(1, Math.floor(plotW / (longest * 7 + 12)));
    const every = Math.max(1, Math.ceil(n / slots));
    pts.forEach((d, i) => {
      if (i % every !== 0) return;
      svg.appendChild(svgEl("line", { class: "axis", x1: x(i), x2: x(i), y1: top + plotH, y2: top + plotH + 4 }));
      svg.appendChild(svgEl("text", { x: x(i), y: top + plotH + 18, "text-anchor": "middle", "font-size": 12 }, d.label));
    });

    const path = pts.map((d, i) => (i ? "L" : "M") + x(i).toFixed(1) + " " + y(d.value).toFixed(1)).join(" ");
    svg.appendChild(svgEl("path", { class: "series", d: path }));
    if (n <= 40) {
      pts.forEach((d, i) => {
        const c = svgEl("circle", { class: "dot", cx: x(i), cy: y(d.value), r: 3.5 });
        c.appendChild(svgEl("title", {}, d.label + ": " + d.value.toLocaleString("en-US")));
        svg.appendChild(c);
      });
    }

    svg.appendChild(svgEl("text", {
      class: "axis-title", x: left + plotW / 2, y: H - 8, "text-anchor": "middle", "font-size": 12,
    }, p.label_column || ""));
    const yTitle = svgEl("text", {
      class: "axis-title", "text-anchor": "middle", "font-size": 12,
      transform: "translate(12 " + (top + plotH / 2) + ") rotate(-90)",
    }, p.value_column || "");
    svg.appendChild(yTitle);
    el.answer.appendChild(svg);
  }

  loadInfo();
})();
