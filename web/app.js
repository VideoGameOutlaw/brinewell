'use strict';
const $ = (id) => document.getElementById(id);
const palette = ['#6fb7b1', '#f2c48d', '#d08a68', '#9aa77a', '#b9b3c9', '#e0a3b5', '#7fa4d8', '#c7d6a0'];

// Salt marsh at dusk: layered sky, sun, reeds and still pools.
function drawMarsh() {
  const c = $('marsh'), r = c.getBoundingClientRect(), d = window.devicePixelRatio || 1;
  c.width = Math.max(1, r.width * d); c.height = Math.max(1, r.height * d);
  const g = c.getContext('2d'), w = c.width, h = c.height;
  const sky = g.createLinearGradient(0, 0, 0, h);
  sky.addColorStop(0, '#1b1a2e'); sky.addColorStop(0.45, '#4a3550'); sky.addColorStop(0.75, '#b9705e'); sky.addColorStop(1, '#f2c48d');
  g.fillStyle = sky; g.fillRect(0, 0, w, h);
  g.fillStyle = 'rgba(242,196,141,.9)'; g.beginPath(); g.arc(w * 0.72, h * 0.8, h * 0.13, 0, Math.PI * 2); g.fill();
  let seed = 7; const rnd = () => (seed = (seed * 16807) % 2147483647) / 2147483647;
  g.fillStyle = '#231f33'; g.beginPath(); g.moveTo(0, h);
  for (let x = 0; x <= w; x += w / 40) g.lineTo(x, h * 0.84 + Math.sin(x / w * 9) * h * 0.02);
  g.lineTo(w, h); g.fill();
  for (let i = 0; i < 6; i++) {
    const px = rnd() * w, pw = (0.06 + rnd() * 0.12) * w, py = h * (0.9 + rnd() * 0.06);
    const pool = g.createLinearGradient(0, py - 6 * d, 0, py + 6 * d);
    pool.addColorStop(0, 'rgba(242,196,141,.55)'); pool.addColorStop(1, 'rgba(111,183,177,.35)');
    g.fillStyle = pool; g.beginPath(); g.ellipse(px, py, pw / 2, 5 * d, 0, 0, Math.PI * 2); g.fill();
  }
  g.strokeStyle = 'rgba(20,18,30,.9)'; g.lineWidth = 1.2 * d;
  for (let i = 0; i < 160; i++) {
    const x = rnd() * w, base = h * (0.85 + rnd() * 0.15), len = h * (0.06 + rnd() * 0.12), lean = (rnd() - 0.5) * 14 * d;
    g.beginPath(); g.moveTo(x, base); g.quadraticCurveTo(x + lean / 2, base - len / 2, x + lean, base - len); g.stroke();
  }
}

let last = null;
function drawChart(res) {
  const c = $('chart'), d = window.devicePixelRatio || 1, box = c.getBoundingClientRect();
  c.width = Math.max(1, Math.round(box.width * d)); c.height = Math.max(1, Math.round(box.height * d));
  const g = c.getContext('2d'), w = box.width, h = box.height, pad = { l: 56, r: 14, t: 14, b: 26 };
  g.setTransform(d, 0, 0, d, 0, 0);
  g.fillStyle = 'rgba(27,26,46,1)'; g.fillRect(0, 0, w, h);
  let lo = Infinity, hi = -Infinity;
  for (const s of res.series) for (const v of s.v) if (v !== null) { lo = Math.min(lo, v); hi = Math.max(hi, v); }
  g.font = '12px "SF Mono", Menlo, Consolas, monospace'; g.fillStyle = '#b9b3c9';
  if (!isFinite(lo)) { g.fillText('no data in this range', pad.l, h / 2); return; }
  if (lo === hi) { lo -= 1; hi += 1; }
  const x = (t) => pad.l + (t - res.start) / Math.max(1, res.end - res.start) * (w - pad.l - pad.r);
  const y = (v) => h - pad.b - (v - lo) / (hi - lo) * (h - pad.t - pad.b);
  g.strokeStyle = 'rgba(185,179,201,.18)'; g.lineWidth = 1;
  for (let i = 0; i <= 4; i++) {
    const v = lo + (hi - lo) * i / 4, yy = y(v);
    g.beginPath(); g.moveTo(pad.l, yy); g.lineTo(w - pad.r, yy); g.stroke();
    g.fillText(Number(v.toPrecision(4)).toString(), 4, yy + 4);
  }
  for (let i = 0; i <= 4; i++) {
    const t = res.start + (res.end - res.start) * i / 4, d = new Date(t);
    const label = String(d.getUTCHours()).padStart(2, '0') + ':' + String(d.getUTCMinutes()).padStart(2, '0');
    g.fillText(label, Math.min(w - 44, x(t) - 16), h - 8);
  }
  res.series.forEach((s, i) => {
    g.strokeStyle = palette[i % palette.length]; g.lineWidth = 1.8; g.beginPath();
    let pen = false, prev = null;
    s.t.forEach((t, k) => {
      const v = s.v[k];
      if (v === null || (prev !== null && t - prev > res.step)) pen = false;
      if (v === null) { prev = t; return; }
      if (pen) g.lineTo(x(t), y(v)); else g.moveTo(x(t), y(v));
      pen = true; prev = t;
    });
    g.stroke();
  });
}

function fillTable(res) {
  const body = $('table').tBodies[0];
  body.textContent = '';
  res.series.forEach((s, i) => {
    const tr = body.insertRow(), name = tr.insertCell(), val = tr.insertCell(), n = tr.insertCell();
    const sw = document.createElement('span'); sw.className = 'sw'; sw.style.background = palette[i % palette.length];
    name.append(sw, s.metric);
    const v = s.v[s.v.length - 1];
    val.textContent = v === null ? 'NaN' : Number(v.toPrecision(6)).toString();
    n.textContent = s.t.length;
  });
}

function run() {
  const status = $('status');
  const out = JSON.parse(brinewell.query($('expr').value, Number($('step').value), Number($('range').value)));
  if (out.error) { status.textContent = out.error; status.className = 'err'; return; }
  status.className = '';
  const pts = out.series.reduce((a, s) => a + s.t.length, 0);
  status.textContent = `${out.series.length} series, ${pts} points.`;
  last = out; drawChart(out); fillTable(out);
}

function showBits() {
  const out = JSON.parse(brinewell.encode($('series').value, Number($('count').value)));
  const box = $('bits'); box.textContent = '';
  if (out.error) { $('ratio').textContent = out.error; return; }
  $('ratio').textContent = `${out.samples} samples in ${out.bytes} bytes (${(out.bytes / out.samples).toFixed(2)} bytes each; ${out.raw} bytes uncompressed).`;
  for (const s of out.spans) {
    const el = document.createElement('span');
    el.className = 'k-' + s.Kind; el.textContent = out.bits.slice(s.Start, s.Start + s.Len);
    el.tabIndex = 0;
    const show = () => {
      for (const o of box.querySelectorAll('.on')) o.classList.remove('on');
      el.classList.add('on');
      $('field').textContent = `sample ${s.Sample}, ${s.Kind}, ${s.Len} bits: ${s.Detail}`;
    };
    el.addEventListener('mouseenter', show); el.addEventListener('focus', show); el.addEventListener('click', show);
    box.append(el);
  }
}

window.brinewellReady = () => {
  const info = JSON.parse(brinewell.info());
  const sel = $('series');
  for (const name of info.series) { const o = document.createElement('option'); o.textContent = name; sel.append(o); }
  sel.value = info.series.find((s) => s.startsWith('requests_total')) || info.series[0];
  $('status').textContent = `Ready: ${info.series.length} series, ${info.blocks} blocks on the in-memory disk.`;
  run(); showBits();
  document.documentElement.dataset.ready = 'yes';
};

$('qform').addEventListener('submit', (e) => { e.preventDefault(); run(); });
for (const b of document.querySelectorAll('.examples button')) b.addEventListener('click', () => { $('expr').value = b.dataset.q; run(); });
$('expr').addEventListener('keydown', (e) => { if (e.key === 'Enter' && !e.shiftKey) { e.preventDefault(); run(); } });
$('range').addEventListener('change', run); $('step').addEventListener('change', run);
$('series').addEventListener('change', showBits); $('count').addEventListener('change', showBits);
addEventListener('resize', () => { drawMarsh(); if (last) drawChart(last); });
drawMarsh();
const go = new Go();
WebAssembly.instantiateStreaming(fetch('brinewell.wasm'), go.importObject)
  .then((r) => go.run(r.instance))
  .catch((e) => { $('status').textContent = 'Could not start: ' + e; $('status').className = 'err'; });
