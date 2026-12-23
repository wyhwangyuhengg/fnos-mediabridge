/* MediaBridge management UI - no external dependencies */
let S = null, cfg = null, editing = -2, scriptLoadedFor = '';
const $ = (s) => document.querySelector(s);
const esc = (s) => String(s == null ? '' : s).replace(/[&<>"']/g, c => ({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[c]));
const optHTML = (o, cur) => {
  const v = typeof o === 'string' ? o : o.v, l = typeof o === 'string' ? o : o.l;
  return `<option value="${esc(v)}" ${String(cur) === String(v) ? 'selected' : ''}>${esc(l)}</option>`;
};

async function api(path, opts) {
  // relative paths keep the UI working both on the port entry and under
  // the unified-gateway prefix (/app/mediabridge/)
  const r = await fetch(String(path).replace(/^\//, ''), opts);
  const j = await r.json().catch(() => ({}));
  if (!r.ok) throw new Error(j.error || ('HTTP ' + r.status));
  return j;
}
function post(path, body) {
  return api(path, {method:'POST', headers:{'Content-Type':'application/json'}, body: JSON.stringify(body || {})});
}
function toast(msg, err) {
  const t = $('#toast'); t.textContent = msg; t.className = 'toast show' + (err ? ' err' : '');
  clearTimeout(t._t); t._t = setTimeout(() => t.className = 'toast', 2600);
}
function ok(msg) { toast(msg); }
function fail(e) { toast(e.message || String(e), true); }

/* ---------- Simple / advanced mode ----------
   Simple mode (default) hides the expert fields. Hidden fields keep their
   stored values: both rendering AND saving walk visibleDefs() only. */
let simpleMode = localStorage.getItem('mb_simple') !== '0';
function visibleDefs(defs) { return simpleMode ? defs.filter(f => !f.adv) : defs; }
function setMode(simple) {
  simpleMode = simple;
  try { localStorage.setItem('mb_simple', simple ? '1' : '0'); } catch (e) { /* ignore */ }
  document.body.classList.toggle('simple', simple);
  const b = $('#mode-btn');
  if (b) b.textContent = simple ? '高级模式' : '简易模式';
  if (cfg) {
    renderDavForm(); renderStrmForm(); renderPortmapForm();
    if (!$('#tunnel-editor').classList.contains('hidden')) closeEditor();
  }
}
function toggleMode() { setMode(!simpleMode); }
setMode(simpleMode);

/* ---------- Page routing ----------
   Each menu entry owns exactly one <section class="tab">. The hash keeps the
   current page across reloads and makes browser back/forward work. */
const TABS = ['overview', 'webdav', 'tunnels', 'portmap', 'strm', 'scripts', 'logs', 'help'];
function tabFromHash() {
  const h = (location.hash || '').replace(/^#\/?/, '').split(/[?&]/)[0];
  return TABS.indexOf(h) >= 0 ? h : 'overview';
}
function applyTab(name) {
  if (TABS.indexOf(name) < 0) name = 'overview';
  document.querySelectorAll('nav a').forEach(a => a.classList.toggle('active', a.dataset.tab === name));
  document.querySelectorAll('.tab').forEach(s => s.classList.toggle('active', s.id === 'tab-' + name));
  window.scrollTo({top: 0, behavior: 'instant'});
  // Only the data needed by the visible page is loaded on navigation.
  if (name === 'logs') loadLogs();
  if (name === 'scripts') loadScript();
  if (name === 'strm') refreshStrmStatus();
  if (name === 'portmap') refreshPortmap();
  if (name === 'tunnels' || name === 'overview') refresh();
}
function switchTab(name) {
  const h = '#/' + name;
  if (location.hash === h) applyTab(name);
  else location.hash = h; // hashchange -> applyTab
}
document.querySelectorAll('nav a').forEach(a => a.onclick = () => switchTab(a.dataset.tab));
window.addEventListener('hashchange', () => applyTab(tabFromHash()));

function renderAll() {
  $('#badge').textContent = '● 运行中 · ' + Math.floor(S.uptime / 60) + ' 分钟';
  $('#badge').className = 'badge';
  $('#ver').textContent = 'v' + S.version;
  renderOverview(); renderQuick(S.quick); renderDavForm(); renderTunnels();
  renderStrmForm(); renderStrmStatus(); renderTlsStatus(); renderScriptSelect();
  renderPortmapForm(); renderPortmapStatus();
  if (tabFromHash() === 'logs') loadLogs();
}
async function refresh() {
  try {
    S = await api('/api/state');
    cfg = S.config;
    renderAll();
  } catch (e) {
    $('#badge').textContent = '● 连接失败'; $('#badge').className = 'badge off';
    fail(e);
  }
}

function renderOverview() {
  const d = S.webdav, c = cfg.webdav;
  $('#dav-status').textContent = c.enable ? '已启用' : '已停用';
  $('#dav-status').className = 'pill ' + (c.enable ? 'on' : 'off');
  const rows = [
    ['服务端口', c.port], ['访问路径', (c.prefix || '/dav') + '/'],
    ['内网地址', 'http://<NAS-IP>:' + c.port + (c.prefix || '/dav') + '/'],
    ['媒体目录', c.root], ['访问模式', c.read_only ? '只读（推荐）' : '可读写'],
    ['认证', c.user ? 'Basic: ' + c.user : '匿名访问'],
    ['HTTPS', (S.webdav_tls && S.webdav_tls.active)
      ? '已启用 · ' + S.webdav_tls.port + ' · ' + (S.webdav_tls.cert_mode === 'custom' ? '自定义证书' : '自签证书')
      : '未启用'],
  ];
  $('#dav-kv').innerHTML = rows.map(r => `<tr><td>${esc(r[0])}</td><td>${esc(r[1])}</td></tr>`).join('');
  const ts = S.tunnels;
  $('#tunnel-overview').innerHTML = ts.length ? ts.map(t => `
    <div class="tunnel-item" style="padding:10px 12px;margin-bottom:8px">
      <div class="tunnel-head"><span class="dot ${t.enable ? (t.running ? 'on' : 'off') : ''}"></span>
        <b>${esc(t.name)}</b><span class="sp"></span><span class="pill ${t.running ? 'on' : ''}">${t.enable ? (t.running ? '打洞中' : '未运行') : '已停用'}</span></div>
      <div class="tunnel-meta">
        <span>公网 <b>${t.public_addr && t.public_port ? esc(t.public_addr + ':' + t.public_port) : '—'}</b></span>
        <span>${esc(t.protocol || '—')}</span><span>绑定 ${esc(t.args ? (t.args.match(/-b \S+/) || ['','—'])[0].slice(3) : '—')}</span>
        ${t.ip4p ? `<span>IP4P <b>${esc(t.ip4p)}</b></span>` : ''}
        ${t.portmap_external ? `<span>网关随机端口 <b>${esc(t.portmap_external)}</b>${t.portmap_verified ? '（已确认）' : '（未确认）'}</span>` : ''}
        ${t.portmap_verify_note && !t.portmap_verified ? `<span style="color:#dc2626">${esc(t.portmap_verify_note)}</span>` : ''}
        ${t.last_error ? `<span style="color:#dc2626">${esc(t.last_error)}</span>` : ''}
      </div></div>`).join('') : '<p class="hint">暂无隧道，请到「STUN 隧道」新增。</p>';
  const ss = S.strm || {};
  $('#strm-pill').textContent = ss.enable ? (ss.last_error ? '等待映射' : '已启用') : '已停用';
  $('#strm-pill').className = 'pill ' + (ss.enable && !ss.last_error ? 'on' : ss.enable ? 'off' : '');
  $('#strm-overview-kv').innerHTML = [
    ['当前基址', ss.base || '—'], ['主机 / 端口', (ss.host || '—') + ' : ' + (ss.port || '—')],
    ['协议 / 主机来源', (ss.protocol || '—') + ' / ' + (ss.host_mode === 'domain' ? '固定域名' : 'STUN 外部 IP')],
    ['端口模式', ss.port_mode === 'fixed' ? '固定端口 ' + (ss.fixed_port || '—') : '随 STUN 映射变化'],
    ['.strm 文件数', ss.count || 0], ['输出目录', ss.output_dir || '—'],
    ['上次增量变更', ss.last_change || '—'],
  ].map(r => `<tr><td>${esc(r[0])}</td><td>${esc(r[1])}</td></tr>`).join('');
  $('#recent-logs').textContent = (S.logs || []).slice(-20).join('\n') || '暂无日志';
}

/* ---------- One-click public access ---------- */
function renderQuick(q) {
  q = q || {};
  const pill = $('#quick-pill'), btn = $('#quick-btn'), url = $('#quick-url');
  if (!pill || !btn || !url) return;
  pill.textContent = q.enable ? (q.ready ? '已连通' : '准备中') : '已关闭';
  pill.className = 'pill ' + (q.ready ? 'on' : q.enable ? 'off' : '');
  btn.textContent = q.enable ? '关闭公网直连' : '一键开启公网直连';
  btn.className = 'btn ' + (q.enable ? '' : 'primary');
  btn.disabled = false;
  url.textContent = q.public_url || '尚未获取到公网地址';
  $('#quick-reason').textContent = q.reason || '';
  $('#quick-meta').innerHTML = [
    ['内网地址', q.lan_url], ['上级网关', q.gateway],
    ['打洞端口', q.punch_port], ['网关映射', q.portmap_verified ? '已确认' : '未确认'],
  ].map(r => `<span>${esc(r[0])} <b>${esc(r[1] || '—')}</b></span>`).join('');
}
function copyQuick() {
  const t = $('#quick-url').textContent;
  if (!t || t.indexOf('://') < 0) return toast('还没有可复制的公网地址', true);
  if (navigator.clipboard && navigator.clipboard.writeText) {
    navigator.clipboard.writeText(t).then(() => ok('已复制公网地址')).catch(() => legacyCopy(t));
  } else legacyCopy(t);
}
function legacyCopy(t) {
  const ta = document.createElement('textarea');
  ta.value = t; document.body.appendChild(ta); ta.select();
  try { document.execCommand('copy'); ok('已复制公网地址'); } catch (e) { fail(e); }
  document.body.removeChild(ta);
}
async function quickToggle() {
  if (!S) return;
  const btn = $('#quick-btn');
  if (btn.disabled) return;
  btn.disabled = true; btn.textContent = '处理中…';
  try {
    const j = await post('/api/quick', {enable: !(S.quick && S.quick.enable)});
    S = j.state; cfg = S.config;
    renderAll();
    ok(j.quick.enable ? '已开启公网直连，正在建立映射' : '已关闭公网直连');
  } catch (e) { renderQuick(S && S.quick); fail(e); }
}

/* ---------- WebDAV form ---------- */
const davDefs = [
  {k:'enable', l:'启用 WebDAV 服务', t:'check'},
  {k:'port', l:'服务端口', t:'number'},
  {k:'root', l:'媒体根目录（飞牛绝对路径）', t:'text', ph:'/vol1/1000/Media'},
  {k:'user', l:'Basic 认证用户名（留空=匿名）', t:'text'},
  {k:'pass', l:'Basic 认证密码', t:'text'},
  {k:'prefix', l:'URL 路径前缀', t:'text', ph:'/dav', adv:true},
  {k:'read_only', l:'只读（禁止上传/删除/改名）', t:'check', adv:true},
  {k:'tls_enable', l:'同时启用 HTTPS（HTTP 端口保留，双端口）', t:'check', adv:true},
  {k:'tls_port', l:'HTTPS 端口', t:'number', adv:true},
  {k:'cert_mode', l:'证书来源', t:'select', adv:true, o:[
    {v:'selfsigned', l:'自动生成自签证书（存在应用数据目录）'},
    {v:'custom', l:'自定义证书 / 密钥文件'}]},
  {k:'cert_file', l:'自定义证书 PEM 路径（custom 模式）', t:'text', ph:'/vol1/1000/certs/fullchain.pem', adv:true},
  {k:'key_file', l:'自定义密钥 PEM 路径（custom 模式）', t:'text', ph:'/vol1/1000/certs/privkey.pem', adv:true},
  {k:'tls_domains', l:'自签证书附加域名/IP（SAN，逗号分隔）', t:'text', ph:'media.example.com,192.168.1.10', adv:true},
];
function renderDavForm() {
  $('#dav-form').innerHTML = visibleDefs(davDefs).map(f => {
    if (f.t === 'check') return `<label class="check"><input type="checkbox" id="dav-${f.k}" ${cfg.webdav[f.k] ? 'checked' : ''}><span>${f.l}</span></label>`;
    if (f.t === 'select') return `<label><span>${f.l}</span><select id="dav-${f.k}">${f.o.map(o => optHTML(o, cfg.webdav[f.k])).join('')}</select></label>`;
    return `<label><span>${f.l}</span><input type="${f.t}" id="dav-${f.k}" value="${esc(cfg.webdav[f.k])}" placeholder="${esc(f.ph||'')}"></label>`;
  }).join('');
}
function saveDav() {
  visibleDefs(davDefs).forEach(f => {
    const el = $('#dav-' + f.k);
    cfg.webdav[f.k] = f.t === 'check' ? el.checked : (f.t === 'number' ? parseInt(el.value, 10) || 0 : el.value);
  });
  post('/api/config', cfg).then(() => { ok('WebDAV 配置已保存并重载'); refresh(); }).catch(fail);
}
function renderTlsStatus() {
  const t = (S && S.webdav_tls) || {};
  $('#tls-kv').innerHTML = [
    ['HTTPS 状态', t.active ? '运行中' : '未启用'],
    ['HTTPS 端口', t.port || '—'],
    ['证书来源', t.cert_mode === 'custom' ? '自定义证书' : '自动生成自签证书'],
    ['证书文件', t.cert || '—'],
    ['密钥文件', t.key || '—'],
    ['内网访问', t.active ? 'https://<NAS-IP>:' + t.port + (cfg.webdav.prefix || '/dav') + '/' : '—'],
  ].map(r => `<tr><td>${esc(r[0])}</td><td>${esc(r[1])}</td></tr>`).join('');
}
function viewSelfSigned() {
  api('/api/certs/selfsigned').then(j => {
    $('#tls-output').textContent = j.pem
      ? '路径: ' + j.path + '\n\n' + j.pem
      : '尚未生成。请在上方启用 HTTPS 并保存后，应用会自动生成自签证书（支持在「附加域名/IP」中填 SAN）。';
  }).catch(e => { $('#tls-output').textContent = String(e); fail(e); });
}

/* ---------- Tunnels ---------- */
const tunDefs = [
  {k:'name', l:'名称', t:'text'},
  {k:'enable', l:'启用', t:'check'},
  {k:'proto', l:'协议', t:'select', o:['tcp','udp']},
  {k:'stun_server', l:'STUN 服务器 (-s)', t:'text', ph:'turn.cloudflare.com'},
  {k:'http_server', l:'HTTP 保活服务器 (-h，TCP 模式)', t:'text', ph:'qq.com'},
  {k:'keep_alive', l:'保活间隔秒 (-k)', t:'number'},
  {k:'bind_port', l:'绑定端口 (-b)', t:'text', ph:'16602 或 20000-20010', adv:true},
  {k:'punch_port', l:'独立打洞端口（0=沿用绑定端口；双层 NAT 建议另设，如 39033）', t:'number', adv:true},
  {k:'portmap_enable', l:'向上级网关申请 NAT-PMP/PCP 固定映射（需先在「端口映射」启用）', t:'check', adv:true},
  {k:'portmap_external', l:'建议的网关外部端口（0=由网关分配）', t:'number', adv:true},
  {k:'check_cycle', l:'UDP STUN 检查周期 (-c)', t:'number', adv:true},
  {k:'interface', l:'网卡/IP (-i，可选)', t:'text', adv:true},
  {k:'forward', l:'启用内置端口转发 (-t/-p)', t:'check', adv:true},
  {k:'forward_target', l:'转发目标端口', t:'select', adv:true, o:[
    {v:'webdav', l:'功能1 的 WebDAV HTTP 端口（自动跟随）'},
    {v:'webdav_tls', l:'功能1 的 WebDAV HTTPS 端口（strm 用 https 时选此项）'},
    {v:'public', l:'公网端口（-p 0）'},
    {v:'custom', l:'自定义端口'}]},
  {k:'forward_ip', l:'转发目标地址 (-t)', t:'text', ph:'127.0.0.1', adv:true},
  {k:'forward_port', l:'自定义转发端口 (-p，仅上项选「自定义端口」时生效)', t:'number', adv:true},
  {k:'extra_args', l:'额外参数', t:'text', ph:'-f 0x1', adv:true},
  {k:'note', l:'备注', t:'text', adv:true},
];
function renderTunnels() {
  $('#tunnel-list').innerHTML = (cfg.tunnels || []).map((t, i) => {
    const st = (S.tunnels || []).find(x => x.id === t.id) || {};
    return `<div class="tunnel-item">
      <div class="tunnel-head"><span class="dot ${t.enable ? (st.running ? 'on' : 'off') : ''}"></span>
        <b>${esc(t.name || t.id)}</b><span class="pill">${esc(t.proto || 'tcp').toUpperCase()}</span>
        <span class="pill ${t.enable ? 'on' : 'off'}">${t.enable ? (st.running ? '运行中' : '未启动') : '已停用'}</span>
        <span class="sp"></span>
        <button class="btn small" onclick="editTunnel(${i})">编辑</button>
        <button class="btn small" onclick="toggleTunnel(${i})">${t.enable ? '停用' : '启用'}</button>
        <button class="btn small" onclick="delTunnel(${i})">删除</button></div>
      <div class="tunnel-meta">
        <span>STUN <b>${esc(t.stun_server || '—')}</b></span><span>绑定 <b>${esc(t.bind_port || '—')}</b></span>
        ${t.punch_port ? `<span>打洞 <b>${esc(t.punch_port)}</b></span>` : ''}
        ${st.portmap_external ? `<span>网关随机端口 <b>${esc(st.portmap_external)}</b>${st.portmap_verified ? ' · 已确认' : ' · 未确认'}</span>` : ''}
        <span>公网 <b>${st.public_addr && st.public_port ? esc(st.public_addr + ':' + st.public_port) : '—'}</b></span>
        <span>进程 ${st.pid || '—'}</span><span>重连 ${st.restart_count || 0}</span>
        ${st.last_error ? `<span style="color:#dc2626">${esc(st.last_error)}</span>` : ''}
      </div>
      ${st.args ? `<div class="tunnel-meta"><span>natmap ${esc(st.args)}</span></div>` : ''}
      ${t.note ? `<div class="tunnel-meta"><span>${esc(t.note)}</span></div>` : ''}
    </div>`;
  }).join('') || '<p class="hint">暂无隧道。</p>';
}
function editTunnel(i) {
  editing = i;
  const t = i < 0 ? {
    id:'tunnel-' + Date.now(), name:'新隧道', enable:false, proto:'tcp',
    stun_server:'turn.cloudflare.com', http_server:'qq.com', bind_port:String(cfg.webdav.port),
    punch_port:0, portmap_enable:!!(cfg.portmap && cfg.portmap.enable), portmap_external:0,
    keep_alive:60, check_cycle:0, interface:'', forward:false, forward_target:'webdav',
    forward_ip:'127.0.0.1', forward_port:0, extra_args:'', note:'', script:EXAMPLE
  } : cfg.tunnels[i];
  $('#editor-title').textContent = i < 0 ? '新增隧道' : '编辑：' + (t.name || t.id);
  $('#tunnel-fields').innerHTML = visibleDefs(tunDefs).map(f => f.t === 'check'
    ? `<label class="check"><input type="checkbox" id="tun-${f.k}" ${t[f.k] ? 'checked' : ''}><span>${f.l}</span></label>`
    : f.t === 'select'
      ? `<label><span>${f.l}</span><select id="tun-${f.k}">${f.o.map(o => optHTML(o, t[f.k])).join('')}</select></label>`
      : `<label><span>${f.l}</span><input type="${f.t}" id="tun-${f.k}" value="${esc(t[f.k])}" placeholder="${esc(f.ph||'')}"></label>`).join('');
  $('#tunnel-fields').dataset.id = t.id;
  $('#tunnel-fields').dataset.i = i;
  $('#tunnel-editor').classList.remove('hidden');
  $('#tunnel-editor').scrollIntoView({behavior:'smooth'});
}
function closeEditor() { editing = -2; $('#tunnel-editor').classList.add('hidden'); }
function newTunnel() { editTunnel(-1); }
function saveTunnel() {
  const i = parseInt($('#tunnel-fields').dataset.i, 10);
  const id = $('#tunnel-fields').dataset.id;
  const t = i >= 0 ? Object.assign({}, cfg.tunnels[i]) : {id, script:EXAMPLE};
  visibleDefs(tunDefs).forEach(f => {
    const el = $('#tun-' + f.k);
    t[f.k] = f.t === 'check' ? el.checked : (f.t === 'number' ? (parseInt(el.value, 10) || 0) : el.value);
  });
  if (i >= 0) cfg.tunnels[i] = t; else cfg.tunnels.push(t);
  post('/api/config', cfg).then(() => { ok('隧道配置已保存'); closeEditor(); refresh(); }).catch(fail);
}
function toggleTunnel(i) { cfg.tunnels[i].enable = !cfg.tunnels[i].enable;
  post('/api/config', cfg).then(() => { ok('已更新'); refresh(); }).catch(fail); }
function delTunnel(i) {
  if (!confirm('确定删除隧道「' + (cfg.tunnels[i].name || cfg.tunnels[i].id) + '」？其触发脚本文件也会一并移除。')) return;
  cfg.tunnels.splice(i, 1);
  post('/api/config', cfg).then(() => { ok('已删除'); closeEditor(); refresh(); }).catch(fail);
}

/* ---------- STRM generation ---------- */
const strmDefs = [
  {k:'enable', l:'启用 STRM 生成与目录增量监控', t:'check'},
  {k:'output_dir', l:'STRM 输出目录（飞牛绝对路径）', t:'text', ph:'/vol1/1000/Strm'},
  {k:'host_mode', l:'主机来源', t:'select', o:[
    {v:'stun', l:'STUN 穿透的外部 IP'},
    {v:'domain', l:'固定域名 / DDNS'}]},
  {k:'domain', l:'固定域名（上项选「固定域名」时生效，可填 media.example.com）', t:'text'},
  {k:'protocol', l:'协议', t:'select', o:[{v:'http', l:'http'}, {v:'https', l:'https'}]},
  {k:'embed_auth', l:'在 URL 中嵌入 WebDAV Basic 凭据', t:'check'},
  {k:'source_dir', l:'来源子目录（留空 = 功能1 的媒体根目录）', t:'text', adv:true},
  {k:'exts', l:'媒体扩展名（逗号分隔）', t:'text', adv:true},
  {k:'tunnel_id', l:'来源隧道（stun 模式提供公网 IP 与端口）', t:'tunnels', adv:true},
  {k:'port_mode', l:'端口来源', t:'select', adv:true, o:[
    {v:'stun', l:'随 STUN 映射变化（默认）'},
    {v:'fixed', l:'固定端口（配合 NAT-PMP/PCP 固定映射）'}]},
  {k:'fixed_port', l:'固定端口（上项选「固定端口」时生效）', t:'number', adv:true},
  {k:'scan_interval', l:'目录检测间隔（秒）', t:'number', adv:true},
];
function renderStrmForm() {
  const c = cfg.strm || {};
  $('#strm-form').innerHTML = visibleDefs(strmDefs).map(f => {
    if (f.t === 'check') return `<label class="check"><input type="checkbox" id="strm-${f.k}" ${c[f.k] ? 'checked' : ''}><span>${f.l}</span></label>`;
    if (f.t === 'select') return `<label><span>${f.l}</span><select id="strm-${f.k}">${f.o.map(o => optHTML(o, c[f.k])).join('')}</select></label>`;
    if (f.t === 'tunnels') return `<label><span>${f.l}</span><select id="strm-${f.k}">${(cfg.tunnels || []).map(t => `<option value="${esc(t.id)}" ${c.tunnel_id === t.id ? 'selected' : ''}>${esc(t.name || t.id)}</option>`).join('')}</select></label>`;
    return `<label><span>${f.l}</span><input type="${f.t}" id="strm-${f.k}" value="${esc(c[f.k])}" placeholder="${esc(f.ph || '')}"></label>`;
  }).join('');
}
function strmRows(s) {
  return [
    ['当前访问基址', s.base || '—'],
    ['主机 / 端口', (s.host || '—') + ' : ' + (s.port || '—')],
    ['协议 / 主机来源', (s.protocol || '—') + ' / ' + (s.host_mode === 'domain' ? '固定域名' : 'STUN 外部 IP')],
    ['端口模式', s.port_mode === 'fixed' ? '固定端口 ' + (s.fixed_port || '—') : '随 STUN 映射变化'],
    ['端口来源隧道', s.tunnel_id || '—'],
    ['来源目录', s.source_dir || '—'],
    ['输出目录', s.output_dir || '—'],
    ['.strm 文件数', s.count || 0],
    ['上次扫描', s.last_scan || '—'],
    ['上次增量变更', s.last_change || '—'],
    ['上次结果', s.last_result || '—'],
    ['示例 URL', s.sample || '—'],
  ];
}
function renderStrmStatus(s) {
  const st = s || (S && S.strm) || {};
  $('#strm-status-kv').innerHTML = strmRows(st).map(r => `<tr><td>${esc(r[0])}</td><td>${esc(r[1])}</td></tr>`).join('');
  const p = $('#strm-state-pill');
  p.textContent = st.enable ? (st.last_error ? '等待 STUN 映射' : '运行中') : '已停用';
  p.className = 'pill ' + (st.enable && !st.last_error ? 'on' : st.enable ? 'off' : '');
}
async function refreshStrmStatus() {
  try { renderStrmStatus(await api('/api/strm/status')); } catch (e) { /* ignore */ }
}
function strmOut(x) { $('#strm-output').textContent = typeof x === 'string' ? x : JSON.stringify(x, null, 2); }
function saveStrm() {
  visibleDefs(strmDefs).forEach(f => {
    const el = $('#strm-' + f.k);
    cfg.strm[f.k] = f.t === 'check' ? el.checked : (f.t === 'number' ? (parseInt(el.value, 10) || 0) : el.value);
  });
  post('/api/config', cfg).then(() => { ok('STRM 配置已保存并重载'); refresh(); }).catch(fail);
}
async function scanStrm(force) {
  strmOut('扫描中…');
  try {
    const j = await post('/api/strm/scan', {force: !!force});
    const r = j.result;
    strmOut(`新增 ${r.created} / 更新 ${r.updated} / 删除 ${r.removed} / 未变 ${r.skipped} / 共 ${r.total}\n基址: ${r.base}`);
    renderStrmStatus(j.status);
    ok('增量扫描完成');
  } catch (e) { strmOut('失败: ' + e.message); fail(e); }
}
function rebuildStrm() {
  if (!confirm('强制重建会重写全部 .strm 并清理输出目录中的孤儿 .strm 文件，继续？')) return;
  strmOut('重建中…');
  post('/api/strm/rebuild', {}).then(j => {
    const r = j.result;
    strmOut(`重建完成: 新增 ${r.created} / 更新 ${r.updated} / 删除 ${r.removed} / 共 ${r.total}\n基址: ${r.base}`);
    renderStrmStatus(j.status); ok('重建完成');
  }).catch(e => { strmOut('失败: ' + e.message); fail(e); });
}
function previewStrm() {
  api('/api/strm/preview').then(j => {
    strmOut(j.ok ? `基址: ${j.base}\n示例: ${j.sample}` : '暂不可用: ' + j.error);
  }).catch(e => { strmOut('失败: ' + e.message); fail(e); });
}

/* ---------- Port mapping (NAT-PMP / PCP) ---------- */
const portmapDefs = [
  {k:'enable', l:'启用 NAT-PMP / PCP 端口映射（向上级网关申请固定映射）', t:'check'},
  {k:'mode', l:'协议', t:'select', adv:true, o:[
    {v:'auto', l:'自动（先 NAT-PMP，失败再 PCP）'},
    {v:'natpmp', l:'NAT-PMP (RFC 6886)'},
    {v:'pcp', l:'PCP (RFC 6887)'}]},
  {k:'gateway', l:'网关地址（留空 = 自动读取默认网关）', t:'text', ph:'192.168.1.1', adv:true},
  {k:'lifetime', l:'映射租期（秒）', t:'number', adv:true},
];
function renderPortmapForm() {
  const c = (cfg && cfg.portmap) || {};
  $('#portmap-form').innerHTML = visibleDefs(portmapDefs).map(f => {
    if (f.t === 'check') return `<label class="check"><input type="checkbox" id="pm-${f.k}" ${c[f.k] ? 'checked' : ''}><span>${f.l}</span></label>`;
    if (f.t === 'select') return `<label><span>${f.l}</span><select id="pm-${f.k}">${f.o.map(o => optHTML(o, c[f.k])).join('')}</select></label>`;
    return `<label><span>${f.l}</span><input type="${f.t}" id="pm-${f.k}" value="${esc(c[f.k])}" placeholder="${esc(f.ph || '')}"></label>`;
  }).join('');
}
function renderPortmapStatus(d) {
  const p = d || (S && S.portmap) || {};
  $('#portmap-pill').textContent = p.enable ? (p.items && p.items.length ? '已启用' : '未申请') : '已停用';
  $('#portmap-pill').className = 'pill ' + (p.enable ? 'on' : '');
  $('#portmap-kv').innerHTML = [
    ['功能状态', p.enable ? '已启用' : '已停用'],
    ['协议', p.mode || '—'],
    ['网关', p.gateway || '自动探测'],
    ['租期', (p.lifetime || 0) + ' 秒'],
    ['映射数量', (p.items || []).length],
  ].map(r => `<tr><td>${esc(r[0])}</td><td>${esc(r[1])}</td></tr>`).join('');
  const items = p.items || [];
  $('#portmap-items').innerHTML = items.length ? items.map(i => `
    <div class="tunnel-item">
      <div class="tunnel-head"><span class="dot ${i.ok ? 'on' : 'off'}"></span>
        <b>${esc(i.name || i.id)}</b>
        <span class="pill ${i.ok ? 'on' : 'off'}">${i.ok ? '映射成功' : '未建立'}</span>
        <span class="pill ${i.verified ? 'on' : 'off'}">${i.verified ? '网关已确认' : '网关未确认'}</span>
        <span class="sp"></span><span class="pill">${esc(i.protocol || 'tcp').toUpperCase()}</span></div>
      <div class="tunnel-meta">
        <span>网关 ${esc(i.gateway || '—')}</span>
        <span>随机分配外部端口 <b>${esc(i.external_port || '—')}</b></span>
        <span>打洞端口 <b>${esc(i.punch_port || '—')}</b></span>
        <span>到期 ${esc(i.expires || '—')}</span>
        <span>上次续租 ${esc(i.last_renew || '—')}</span>
        ${i.verify_note ? `<span style="color:${i.verified ? '#059669' : '#dc2626'}">${esc(i.verify_note)}</span>` : ''}
        ${i.error ? `<span style="color:#dc2626">${esc(i.error)}</span>` : ''}
      </div></div>`).join('') : '<p class="hint">暂无映射。请到「STUN 隧道」编辑隧道，勾选「向上级网关申请端口映射」并设置独立打洞端口。</p>';
  renderGatewayRules(p.gateway_rules);
}
function renderGatewayRules(g) {
  const box = $('#portmap-gateway'), pill = $('#portmap-gw-pill');
  if (!box) return;
  g = g || {};
  if (pill) {
    pill.textContent = g.available ? `已回查 ${(g.mappings || []).length} 条` : '不可用';
    pill.className = 'pill ' + (g.available ? 'on' : 'off');
  }
  if (!g.available) {
    box.innerHTML = `<p class="hint">${esc(g.error || '未探测到网关 UPnP IGD 服务')}。NAT-PMP/PCP 申请仍可进行，但无法确认规则是否真正生效。</p>`;
    return;
  }
  const maps = g.mappings || [];
  const mine = ((S && S.portmap && S.portmap.items) || []);
  const myPorts = new Set(mine.map(i => String(i.external_port) + '/' + (i.protocol || 'tcp').toLowerCase()));
  box.innerHTML = `<p class="hint">网关 WAN IP <b>${esc(g.external_ip || '—')}</b> · 回查时间 ${esc(g.checked_at || '—')} · 控制地址 ${esc(g.control_url || '—')}</p>` +
    (maps.length ? maps.map(m => {
      const isMine = myPorts.has(String(m.external_port) + '/' + (m.protocol || '').toLowerCase());
      return `<div class="tunnel-item">
        <div class="tunnel-head"><span class="dot ${isMine ? 'on' : ''}"></span>
          <b>${esc(m.external_port)} / ${esc(m.protocol || '').toUpperCase()}</b>
          <span>→ ${esc(m.internal_client)}:${esc(m.internal_port)}</span>
          <span class="sp"></span>${isMine ? '<span class="pill on">本应用申请</span>' : ''}</div>
        <div class="tunnel-meta"><span>${esc(m.description || '—')}</span><span>${m.enabled ? '已启用' : '已停用'}</span></div>
      </div>`;
    }).join('') : '<p class="hint">网关上暂无端口映射规则。</p>');
}
function refreshGatewayRules() {
  return api('/api/portmap/gateway').then(j => { renderGatewayRules(j); return refreshPortmap(); }).catch(fail);
}
function refreshPortmap() {
  return api('/api/portmap/status').then(renderPortmapStatus).catch(e => { /* state may be unavailable */ });
}
function savePortmap() {
  visibleDefs(portmapDefs).forEach(f => {
    const el = $('#pm-' + f.k);
    cfg.portmap[f.k] = f.t === 'check' ? el.checked : (f.t === 'number' ? (parseInt(el.value, 10) || 0) : el.value);
  });
  post('/api/config', cfg).then(() => { ok('端口映射配置已保存并重载'); refresh(); }).catch(fail);
}
function renewPortmap() {
  $('#portmap-output').textContent = '正在重新申请映射…';
  post('/api/portmap/renew', {}).then(j => {
    $('#portmap-output').textContent = JSON.stringify(j.items || j, null, 2);
    renderPortmapStatus(j); ok('已重新申请');
  }).catch(e => { $('#portmap-output').textContent = '失败: ' + e.message; fail(e); });
}

/* ---------- Scripts ---------- */
const EXAMPLE = `#!/bin/sh
# MediaBridge 触发脚本
# $1 公网地址  $2 公网端口  $3 IP4P  $4 本地绑定端口  $5 协议  $6 内网地址
# 环境变量: MEDIABRIDGE_PUBLIC_ADDR / _PUBLIC_PORT / _IP4P / _PRIVATE_PORT /
#           _PROTOCOL / _PRIVATE_ADDR / _WEBDAV_PORT / _WEBDAV_URL / _VAR
echo "[$(date '+%F %T')] 映射更新: $5 $1:$2 -> $6:$4" >> "$MEDIABRIDGE_VAR/logs/notify.log"

# 示例：推送到企业微信机器人（替换 YOUR_KEY 后取消注释）
# curl -sS -X POST "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=YOUR_KEY" \\
#   -H 'Content-Type: application/json' \\
#   -d "{\\"msgtype\\":\\"text\\",\\"text\\":{\\"content\\":\\"WebDAV: $MEDIABRIDGE_WEBDAV_URL\\"}}"
`;
function renderScriptSelect() {
  const sel = $('#script-tunnel'), cur = sel.value;
  sel.innerHTML = (cfg.tunnels || []).map(t => `<option value="${esc(t.id)}">${esc(t.name || t.id)}</option>`).join('');
  if (cur && (cfg.tunnels || []).some(t => t.id === cur)) sel.value = cur;
}
function currentTunnel() {
  const id = $('#script-tunnel').value;
  return (cfg.tunnels || []).find(t => t.id === id);
}
function loadScript() {
  if (!cfg) return;
  renderScriptSelect();
  const t = currentTunnel(); const id = t ? t.id : '';
  if (id && id !== scriptLoadedFor) {
    $('#script-body').value = t.script || ''; scriptLoadedFor = id;
  }
  if (!id) $('#script-body').value = '';
}
function saveScript() {
  const t = currentTunnel(); if (!t) return toast('请先新增隧道', true);
  post('/api/tunnels/' + encodeURIComponent(t.id) + '/script', {script: $('#script-body').value})
    .then(() => { ok('脚本已保存'); t.script = $('#script-body').value; scriptLoadedFor = t.id; }).catch(fail);
}
function testScript() {
  const t = currentTunnel(); if (!t) return toast('请先新增隧道', true);
  $('#script-output').textContent = '执行中…';
  post('/api/tunnels/' + encodeURIComponent(t.id) + '/test', {}).then(j => {
    $('#script-output').textContent = (j.output || '(无输出)') + (j.ok ? '' : '\n错误: ' + j.error);
    if (!j.ok) toast('脚本执行返回错误', true); else ok('测试完成');
  }).catch(e => { $('#script-output').textContent = String(e); fail(e); });
}
function resetScript() { $('#script-body').value = EXAMPLE; ok('已填入示例脚本，记得保存'); }

/* ---------- Logs ---------- */
async function loadLogs() {
  try {
    const j = await api('/api/logs?lines=' + ($('#log-lines') ? $('#log-lines').value : 200));
    $('#full-logs').textContent = (j.lines || []).join('\n') || '暂无日志';
  } catch (e) { /* state refresh may have failed too */ }
}
async function clearLogs() {
  try { await api('/api/logs', {method:'DELETE'}); ok('日志已清空'); loadLogs(); } catch (e) { fail(e); }
}

setInterval(() => {
  // Refresh only the visible page; hidden pages are updated on navigation.
  switch (tabFromHash()) {
    case 'overview': case 'tunnels': case 'webdav': refresh(); break;
    case 'logs': loadLogs(); break;
    case 'strm': refreshStrmStatus(); break;
    case 'portmap': refreshPortmap(); break;
  }
}, 10000);
refresh().then(() => applyTab(tabFromHash()));
