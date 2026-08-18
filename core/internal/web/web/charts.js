// GoProxy web UI — hand-rolled SVG charts: donut Gauge, polyline Sparkline
// and a stacked AreaChart (input/output/cache) with hover cursor + tooltip.
// No external chart library — the daemon stays single-binary and offline.
(function () {
  'use strict';

  var NAMESPACE = 'http://www.w3.org/2000/svg';

  function el(tag, attrs) {
    var n = document.createElementNS(NAMESPACE, tag);
    for (var k in attrs) {
      if (Object.prototype.hasOwnProperty.call(attrs, k)) {
        n.setAttribute(k, attrs[k]);
      }
    }
    return n;
  }

  function svg(attrs) {
    var s = el('svg', attrs);
    s.setAttribute('xmlns', NAMESPACE);
    return s;
  }

  // --- Gauge: animated SVG donut showing a 0–100 percent. ---
  // Returns an SVG element; the arc animates via CSS transition on
  // stroke-dashoffset (driven by the .gauge path data attributes set from
  // JS below through an rAF so the transition fires).
  function Gauge(percent, opts) {
    opts = opts || {};
    var size = opts.size || 84;
    var stroke = opts.stroke || 8;
    var radius = (size - stroke) / 2;
    var c = size / 2;
    var circumference = 2 * Math.PI * radius;
    var p = Math.max(0, Math.min(100, Number(percent) || 0));

    var root = svg({
      width: size, height: size, viewBox: '0 0 ' + size + ' ' + size,
      'class': 'gauge' + (opts.className ? ' ' + opts.className : '')
    });
    var track = el('circle', {
      cx: c, cy: c, r: radius, fill: 'none',
      'stroke-width': stroke, 'class': 'gauge-track'
    });
    var arc = el('circle', {
      cx: c, cy: c, r: radius, fill: 'none',
      'stroke-width': stroke, 'class': 'gauge-arc',
      'stroke-linecap': 'round',
      'stroke-dasharray': circumference,
      'stroke-dashoffset': circumference,
      transform: 'rotate(-90 ' + c + ' ' + c + ')'
    });
    root.appendChild(track);
    root.appendChild(arc);
    root._gauge = { arc: arc, circumference: circumference };

    // Two rAF frames: allow the initial style to land, then animate.
    var target = circumference * (1 - p / 100);
    requestAnimationFrame(function () {
      requestAnimationFrame(function () {
        arc.setAttribute('stroke-dashoffset', String(target));
      });
    });
    return root;
  }

  // setGauge(svgRoot, percent) — re-target an existing gauge (no rebuild).
  function setGauge(root, percent) {
    var g = root && root._gauge;
    if (!g) return;
    var p = Math.max(0, Math.min(100, Number(percent) || 0));
    g.arc.setAttribute('stroke-dashoffset', String(g.circumference * (1 - p / 100)));
  }

  // --- Sparkline: minimal polyline of the last N values. ---
  function Sparkline(points, opts) {
    opts = opts || {};
    var w = opts.width || 96;
    var h = opts.height || 28;
    var values = (points || []).map(Number).filter(isFinite);
    var root = svg({ width: w, height: h, viewBox: '0 0 ' + w + ' ' + h, 'class': 'sparkline' });
    if (values.length < 2) {
      var flat = el('line', { x1: 0, y1: h / 2, x2: w, y2: h / 2, 'class': 'spark-line' });
      root.appendChild(flat);
      return root;
    }
    var min = Math.min.apply(null, values);
    var max = Math.max.apply(null, values);
    var range = max - min || 1;
    var pts = values.map(function (v, i) {
      var x = (i / (values.length - 1)) * w;
      var y = h - 2 - ((v - min) / range) * (h - 4);
      return x.toFixed(1) + ',' + y.toFixed(1);
    });
    root.appendChild(el('polyline', { points: pts.join(' '), fill: 'none', 'class': 'spark-line' }));
    return root;
  }

  // --- AreaChart: stacked SVG areas (input/output/cache) with gridlines,
  // x labels and a hover vertical cursor + tooltip. ---
  // series: [{ t: epochMs, input, output, cache }] sorted ascending.
  // Colors: input #1E88E5, output #43A047, cache #FB8C00 (bottom → cache,
  // then output, then input on top) — matches the Statistics dialog legend.
  function AreaChart(series, opts) {
    opts = opts || {};
    var w = opts.width || 640;
    var h = opts.height || 220;
    var pad = { top: 14, right: 12, bottom: 24, left: 12 };
    var innerW = w - pad.left - pad.right;
    var innerH = h - pad.top - pad.bottom;

    var root = svg({ width: w, height: h, viewBox: '0 0 ' + w + ' ' + h, 'class': 'area-chart' });
    var seriesList = (series || []).filter(function (s) { return s && isFinite(s.t); });

    if (seriesList.length < 2) {
      var empty = el('text', { x: pad.left, y: pad.top + 14, 'class': 'chart-empty' });
      empty.textContent = 'Not enough data yet';
      root.appendChild(empty);
      return root;
    }

    var t0 = seriesList[0].t;
    var t1 = seriesList[seriesList.length - 1].t;
    var span = t1 - t0 || 1;

    var maxTotal = 0;
    seriesList.forEach(function (s) {
      var tot = (s.cache || 0) + (s.output || 0) + (s.input || 0);
      if (tot > maxTotal) maxTotal = tot;
    });
    if (maxTotal === 0) maxTotal = 1;

    function xOf(s) { return pad.left + ((s.t - t0) / span) * innerW; }
    function yOf(v) { return pad.top + innerH - (v / maxTotal) * innerH; }

    // Gridlines (5) + y labels in compact units.
    for (var g = 0; g <= 4; g++) {
      var y = pad.top + (innerH / 4) * g;
      root.appendChild(el('line', { x1: pad.left, y1: y, x2: w - pad.right, y2: y, 'class': 'chart-grid' }));
      var val = maxTotal * (1 - g / 4);
      var lbl = el('text', { x: pad.left - 4, y: y + 3, 'class': 'chart-y' });
      lbl.textContent = window.FMT ? window.FMT.compact(val) : Math.round(val);
      root.appendChild(lbl);
    }

    // X labels: first / middle / last bucket (HH:mm).
    function xLabel(label, x) {
      var t = el('text', { x: x, y: h - 6, 'class': 'chart-x' });
      t.textContent = label;
      root.appendChild(t);
    }
    function hhmm(ms) {
      var d = new Date(ms);
      return (d.getHours() < 10 ? '0' : '') + d.getHours() + ':' + (d.getMinutes() < 10 ? '0' : '') + d.getMinutes();
    }
    xLabel(hhmm(t0), pad.left);
    var mid = seriesList[Math.floor(seriesList.length / 2)];
    xLabel(hhmm(mid.t), xOf(mid));
    xLabel(hhmm(t1), w - pad.right);

    // Build stacked polygons bottom-up: cache → output → input.
    var layers = [
      { key: 'cache', className: 'area-cache', below: null },
      { key: 'output', className: 'area-output', below: 'cache' },
      { key: 'input', className: 'area-input', below: 'output' }
    ];
    layers.forEach(function (layer) {
      var pts = [];
      seriesList.forEach(function (s) {
        var base = 0;
        if (layer.below) base = (s[layer.below] || 0);
        if (layer.key === 'input') base = (s.cache || 0) + (s.output || 0);
        var x = xOf(s);
        var topY = yOf(base + (s[layer.key] || 0));
        pts.push(x.toFixed(1) + ',' + topY.toFixed(1));
      });
      // Close the polygon down the right edge and back along the bottom.
      pts.push(xOf(seriesList[seriesList.length - 1]).toFixed(1) + ',' + (pad.top + innerH).toFixed(1));
      pts.push(xOf(seriesList[0]).toFixed(1) + ',' + (pad.top + innerH).toFixed(1));
      root.appendChild(el('polygon', { points: pts.join(' '), 'class': layer.className }));
    });

    // Hover layer: vertical cursor + tooltip.
    var cursor = el('line', { x1: 0, y1: pad.top, x2: 0, y2: pad.top + innerH, 'class': 'chart-cursor' });
    var tooltip = el('g', { 'class': 'chart-tooltip', transform: 'translate(0 0)' });
    var tipRect = el('rect', { rx: 6, ry: 6, 'class': 'chart-tip-bg' });
    var tipText = el('text', { 'class': 'chart-tip-text' });
    tooltip.appendChild(tipRect);
    tooltip.appendChild(tipText);
    root.appendChild(cursor);
    root.appendChild(tooltip);
    cursor.setAttribute('opacity', 0);
    tooltip.setAttribute('opacity', 0);

    var self = root;
    var over = el('rect', {
      x: pad.left, y: pad.top, width: innerW, height: innerH,
      fill: 'transparent', 'class': 'chart-overlay'
    });
    root.appendChild(over);

    function nearest(x) {
      var best = null;
      for (var i = 0; i < seriesList.length; i++) {
        var d = Math.abs(xOf(seriesList[i]) - x);
        if (best === null || d < best.d) { best = { d: d, i: i }; }
      }
      return best.i;
    }

    function show(i) {
      var s = seriesList[i];
      var cx = xOf(s);
      cursor.setAttribute('x1', cx);
      cursor.setAttribute('x2', cx);
      cursor.setAttribute('opacity', 1);
      var lines = [hhmm(s.t)];
      var vals = [['Cache', s.cache], ['Output', s.output], ['Input', s.input]];
      vals.forEach(function (v) {
        if (v[1]) lines.push(v[0] + ': ' + window.FMT.compact(v[1]));
      });
      tipText.textContent = lines.join('  \u2022  ');
      var bbox = tipText.getBBox();
      var tw = bbox.width + 16;
      var th = bbox.height + 8;
      var tx = Math.min(Math.max(cx - tw / 2, 2), w - tw - 2);
      var ty = pad.top + 2;
      tipRect.setAttribute('x', tx);
      tipRect.setAttribute('y', ty);
      tipRect.setAttribute('width', tw);
      tipRect.setAttribute('height', th);
      tipText.setAttribute('x', tx + 8);
      tipText.setAttribute('y', ty + th / 2 + 3.5);
      tooltip.setAttribute('transform', 'translate(0 0)');
      tooltip.setAttribute('opacity', 1);
    }

    over.addEventListener('mousemove', function (e) {
      var rect = root.getBoundingClientRect();
      var x = e.clientX - rect.left;
      show(nearest(x));
    });
    over.addEventListener('mouseleave', function () {
      cursor.setAttribute('opacity', 0);
      tooltip.setAttribute('opacity', 0);
    });

    return root;
  }

  window.Gauge = Gauge;
  window.setGauge = setGauge;
  window.Sparkline = Sparkline;
  window.AreaChart = AreaChart;
})();
