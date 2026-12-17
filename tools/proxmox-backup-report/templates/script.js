(function () {
  var tip = document.getElementById('tip');
  document.querySelectorAll('[title]').forEach(function (el) {
    el.setAttribute('data-tip', el.getAttribute('title'));
    el.removeAttribute('title');
    el.addEventListener('mouseenter', function () { tip.textContent = el.getAttribute('data-tip'); tip.style.display = 'block'; });
    el.addEventListener('mousemove', function (e) {
      var x = e.clientX + 14, y = e.clientY + 14;
      if (x + tip.offsetWidth > window.innerWidth - 8) { x = e.clientX - tip.offsetWidth - 14; }
      if (y + tip.offsetHeight > window.innerHeight - 8) { y = e.clientY - tip.offsetHeight - 14; }
      tip.style.left = x + 'px'; tip.style.top = y + 'px';
    });
    el.addEventListener('mouseleave', function () { tip.style.display = 'none'; });
  });
})();
(function () {
  var controls = document.getElementById('controls');
  if (!controls) { return; }
  controls.hidden = false;
  var filter = 'all', query = '';
  function apply() {
    document.querySelectorAll('tbody tr[data-status]').forEach(function (tr) {
      var st = tr.getAttribute('data-status');
      var okFilter = filter === 'all' || (filter === 'problems' ? st !== 'ok' : st === filter);
      var okQuery = !query || tr.textContent.toLowerCase().indexOf(query) !== -1;
      tr.style.display = okFilter && okQuery ? '' : 'none';
    });
  }
  controls.querySelectorAll('button').forEach(function (b) {
    b.addEventListener('click', function () {
      controls.querySelectorAll('button').forEach(function (x) { x.classList.remove('active'); });
      b.classList.add('active');
      filter = b.getAttribute('data-filter');
      apply();
    });
  });
  document.getElementById('search').addEventListener('input', function (e) {
    query = e.target.value.trim().toLowerCase();
    apply();
  });
})();
// Tabellen sortieren: Klick auf <th data-sort> (Zahlen über data-v an der Zelle)
document.querySelectorAll('table.sortable').forEach(function (table) {
  table.querySelectorAll('th[data-sort]').forEach(function (th, idx) {
    th.style.cursor = 'pointer';
    th.setAttribute('title', 'Sortieren');
    th.addEventListener('click', function () {
      var col = Array.prototype.indexOf.call(th.parentNode.children, th);
      var asc = th.getAttribute('data-dir') !== 'asc';
      table.querySelectorAll('th[data-sort]').forEach(function (x) { x.removeAttribute('data-dir'); });
      th.setAttribute('data-dir', asc ? 'asc' : 'desc');
      var body = table.tBodies[0];
      var rows = Array.prototype.slice.call(body.rows);
      var num = th.getAttribute('data-sort') === 'num';
      rows.sort(function (a, b) {
        var ca = a.cells[col], cb = b.cells[col];
        var va = ca.hasAttribute('data-v') ? ca.getAttribute('data-v') : ca.textContent.trim();
        var vb = cb.hasAttribute('data-v') ? cb.getAttribute('data-v') : cb.textContent.trim();
        var r = num ? (parseFloat(va) || 0) - (parseFloat(vb) || 0) : va.localeCompare(vb, 'de');
        return asc ? r : -r;
      });
      rows.forEach(function (r) { body.appendChild(r); });
    });
  });
});
