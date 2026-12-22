(() => {
  const tokenMeta = document.querySelector('meta[name="session-token"]');
  const SESSION_TOKEN = tokenMeta ? tokenMeta.getAttribute('content') : '';

  const state = {
    presets: [],
    profileState: { activeId: 'default', theme: 'dark', configPath: '', profiles: [] },
    currentHasSavedInvite: false,
    clearInvitePending: false,
    inviteRevealed: false,
    currentHasSavedPairKey: false,
    clearPairKeyPending: false,
    pairKeyRevealed: false,
    status: { state: 'idle', running: false, rttHistory: [], virtualSerial: 'ESP32S3-NET-0001' },
    logs: [],
    diag: null,
    activePresetId: null,
    sse: null,
  };

  const $ = (id) => document.getElementById(id);

  const LED_PRESETS = {
    default: {
      brightness: 25,
      usb: '#2266FF', wifi: '#FFB800', ready: '#00CC44', linked: '#00E5FF',
      debug: '#AA00FF', prog: '#FF5500', error: '#FF1122',
    },
    cyber: {
      brightness: 35,
      usb: '#0066FF', wifi: '#FFD000', ready: '#00FF88', linked: '#00FFFF',
      debug: '#FF00CC', prog: '#FF6600', error: '#FF0033',
    },
    soft: {
      brightness: 12,
      usb: '#3B82F6', wifi: '#F59E0B', ready: '#10B981', linked: '#38BDF8',
      debug: '#A855F7', prog: '#FB923C', error: '#F43F5E',
    },
    off: {
      brightness: 0,
      usb: '#2266FF', wifi: '#FFB800', ready: '#00CC44', linked: '#00E5FF',
      debug: '#AA00FF', prog: '#FF5500', error: '#FF1122',
    },
  };

  const LED_SWATCH_EFFECTS = {
    wifiLedUsb: '常亮',
    wifiLedWifi: '快呼吸',
    wifiLedReady: '慢呼吸',
    wifiLedLinked: '常亮',
    wifiLedDebug: '高频闪烁',
    wifiLedProg: '快脉冲',
    wifiLedError: '双闪告警',
  };

  function syncLedSwatchesUI() {
    const pct = parseInt($('wifiLedBrightness').value, 10);
    $('wifiLedBrightnessVal').textContent = `${Number.isNaN(pct) ? 25 : pct}%`;
    Object.keys(LED_SWATCH_EFFECTS).forEach((id) => {
      const val = ($(id).value || '#000000').toUpperCase();
      $(`${id}Hex`).textContent = `${val} · ${LED_SWATCH_EFFECTS[id]}`;
    });
  }

  function applyLedPreset(presetKey) {
    const p = LED_PRESETS[presetKey] || LED_PRESETS.default;
    $('wifiLedBrightness').value = String(p.brightness);
    $('wifiLedUsb').value = p.usb;
    $('wifiLedWifi').value = p.wifi;
    $('wifiLedReady').value = p.ready;
    $('wifiLedLinked').value = p.linked;
    $('wifiLedDebug').value = p.debug;
    $('wifiLedProg').value = p.prog;
    $('wifiLedError').value = p.error;
    syncLedSwatchesUI();
  }

  function toast(msg, kind = 'info') {
    const el = document.createElement('div');
    el.className = `toast ${kind}`;
    el.textContent = msg;
    $('toastStack').appendChild(el);
    setTimeout(() => el.remove(), 3400);
  }

  async function api(path, options = {}) {
    const headers = Object.assign({ 'X-Session-Token': SESSION_TOKEN }, options.headers || {});
    if (options.body && typeof options.body !== 'string') {
      headers['Content-Type'] = 'application/json';
      options.body = JSON.stringify(options.body);
    }
    const resp = await fetch(path, Object.assign({}, options, { headers }));
    const data = await resp.json().catch(() => ({ ok: false, error: `HTTP ${resp.status}` }));
    if (!resp.ok || data.ok === false) {
      throw new Error(data.error || `请求失败 (${resp.status})`);
    }
    return data;
  }

  function applyTheme(theme) {
    const t = theme === 'light' ? 'light' : 'dark';
    document.documentElement.setAttribute('data-theme', t);
    $('btnTheme').textContent = t === 'dark' ? '切换浅色主题' : '切换深色主题';
    state.profileState.theme = t;
  }

  function currentProfile() {
    return state.profileState.profiles.find((p) => p.id === state.profileState.activeId) || state.profileState.profiles[0];
  }

  function getSelectedMode() {
    const active = document.querySelector('#modeSegment .seg-btn.active');
    return active ? active.dataset.mode : 'tailcat';
  }

  function setSelectedMode(mode) {
    const m = ['tailcat', 'discover', 'lan'].includes(mode) ? mode : 'tailcat';
    document.querySelectorAll('#modeSegment .seg-btn').forEach((b) => {
      b.classList.toggle('active', b.dataset.mode === m);
    });
    $('tailcatFields').classList.toggle('hidden', m !== 'tailcat');
    $('discoverFields').classList.toggle('hidden', m !== 'discover');
    $('lanFields').classList.toggle('hidden', m !== 'lan');
  }

  function getSelectedAuthMode() {
    const active = document.querySelector('#authModeSegment .seg-btn.active');
    return active ? active.dataset.auth : 'pair_key';
  }

  function setSelectedAuthMode(authMode) {
    const a = authMode === 'invite' ? 'invite' : 'pair_key';
    document.querySelectorAll('#authModeSegment .seg-btn').forEach((b) => {
      b.classList.toggle('active', b.dataset.auth === a);
    });
    $('pairKeyBox').classList.toggle('hidden', a !== 'pair_key');
    $('inviteBox').classList.toggle('hidden', a !== 'invite');
  }

  function generateReadablePairKey() {
    const alphabet = '23456789abcdefghjkmnpqrstuvwxyz';
    const bytes = new Uint8Array(8);
    window.crypto.getRandomValues(bytes);
    let p1 = '';
    let p2 = '';
    for (let i = 0; i < 4; i++) p1 += alphabet[bytes[i] % alphabet.length];
    for (let i = 4; i < 8; i++) p2 += alphabet[bytes[i] % alphabet.length];
    return `dap-${p1}-${p2}`;
  }

  function normalizePairKey(key) {
    return key.replace(/^[ \t\r\n]+|[ \t\r\n]+$/g, '');
  }

  function pairKeyError(key) {
    if (/[\r\n]/.test(key)) return '配对口令不能包含换行符';
    const size = new TextEncoder().encode(key).length;
    return size < 6 || size > 127 ? `配对口令须为 6–127 个 UTF-8 字节（当前 ${size} 字节）` : '';
  }

  function readFormConfig() {
    const usbMode = $('cfgUsbMode').value === 'hid' ? 'hid' : 'winusb';
    let pktSize = parseInt($('cfgPacketSize').value, 10) || 512;
    let pktCount = parseInt($('cfgPacketCount').value, 10) || 8;
    if (usbMode === 'hid') {
      pktSize = 64;
      pktCount = 1;
    } else {
      pktSize = Math.max(64, Math.min(1088, pktSize));
      pktCount = Math.max(1, Math.min(16, pktCount));
    }
    const port = Math.max(1, Math.min(65535, parseInt($('cfgPort').value, 10) || 3240));
    const pairDerpHost = $('cfgPairDerpHost').value.trim();
    let pairDerpPort = parseInt($('cfgPairDerpPort').value, 10);
    if (Number.isNaN(pairDerpPort) || pairDerpPort < 1 || pairDerpPort > 65535) pairDerpPort = 443;
    let pairStunPort = parseInt($('cfgPairStunPort').value, 10);
    if (Number.isNaN(pairStunPort) || pairStunPort < 0 || pairStunPort > 65535 || (!pairDerpHost && pairStunPort === 0)) pairStunPort = 3478;
    return {
      mode: getSelectedMode(),
      authMode: getSelectedAuthMode(),
      invite: $('cfgInvite').value.trim(),
      pairKey: normalizePairKey($('cfgPairKey').value),
      pairDerpHost,
      pairDerpPort,
      pairStunPort,
      pairInsecure: !$('cfgPairVerifyCert').checked,
      allowRelay: $('cfgAllowRelay').checked,
      gatewayPortmap: $('cfgGatewayPortmap').checked,
      lanHost: $('cfgLanHost').value.trim(),
      port,
      listen: $('cfgListen').value.trim() || '127.0.0.1:3240',
      usbMode,
      packetSize: pktSize,
      packetCount: pktCount,
      withCDC: $('cfgWithCDC').checked,
      attach: $('cfgAttach').checked,
      usbipBin: $('cfgUsbipBin').value.trim(),
      autoInstallDriver: $('cfgAutoInstall').checked,
      verbose: $('cfgVerbose').checked,
    };
  }

  function checkFormConfig(cfg) {
    const issue = cfg.pairKey && pairKeyError(cfg.pairKey);
    if (issue) throw new Error(issue);
    if (cfg.attach && !cfg.listen.endsWith(':3240')) {
      throw new Error('自动挂载仅支持本机 USB/IP 监听端口 3240，请修改监听地址或关闭自动挂载');
    }
  }

  function syncUSBModeUI() {
    const isHid = $('cfgUsbMode').value === 'hid';
    if (isHid) {
      $('cfgPacketSize').value = '64';
      $('cfgPacketCount').value = '1';
    }
    $('cfgPacketSize').disabled = isHid;
    $('cfgPacketCount').disabled = isHid;
    document.querySelectorAll('#pktSizeChips .chip, #pktCountChips .chip').forEach((c) => {
      c.disabled = isHid;
      if (c.dataset.size) c.classList.toggle('active', String($('cfgPacketSize').value) === c.dataset.size);
      if (c.dataset.cnt) c.classList.toggle('active', String($('cfgPacketCount').value) === c.dataset.cnt);
    });
    const sz = parseInt($('cfgPacketSize').value, 10) || 512;
    if (isHid) {
      $('usbPerfHint').textContent = 'HID v1 兼容模式固定 64B × 1，适合极老版本 IDE 或排查 WinUSB 问题。';
    } else if (sz > 512) {
      $('usbPerfHint').textContent = `当前 ${sz}B 高速包长：推荐用于 OpenOCD / pyOCD（1088B 可单包承载 1 KiB 页）；若 Keil MDK 报异常请切回 512B。`;
    } else {
      $('usbPerfHint').textContent = '512B 严格匹配 USB 2.0 HS Bulk 端点（Keil MDK 推荐）；OpenOCD / pyOCD 可选 1088B × 16。';
    }
  }

  function updateInviteHint(cfg) {
    const profile = currentProfile();
    const typed = cfg.invite;
    if (typed) {
      state.clearInvitePending = false;
      $('inviteStatusHint').textContent = `已输入新邀请码（长度 ${typed.length}），启动时将通过 stdin 安全传入；点击左侧「保存」可 DPAPI 加密留存。`;
      $('btnClearInvite').classList.remove('hidden');
    } else if (state.currentHasSavedInvite && !state.clearInvitePending) {
      $('cfgInvite').placeholder = profile?.inviteUnreadable ? '无法解密已存邀请码' : '已 DPAPI 加密保存（留空沿用，输入新值覆盖）';
      $('inviteStatusHint').textContent = profile?.inviteUnreadable
        ? '无法解密已保存的邀请码。留空保留原密文，输入新值可替换，也可手动清除。'
        : '当前方案已加密保存邀请码，直接点击「启动虚拟 USB」即可使用。';
      $('btnClearInvite').classList.remove('hidden');
    } else {
      $('cfgInvite').placeholder = '粘贴 tc... 邀请码（通过 stdin 安全传入，不出现在命令行）';
      $('inviteStatusHint').textContent = '邀请码包含连接密钥，保存时使用 Windows DPAPI 加密，日志区自动脱敏。';
      $('btnClearInvite').classList.add('hidden');
    }

    const typedPk = cfg.pairKey;
    if (typedPk) {
      state.clearPairKeyPending = false;
      $('pairKeyStatusHint').textContent = pairKeyError(typedPk) || '已输入短配对口令，可复制远端 wifi.txt 模板发给现场人员。点左侧「保存」可 DPAPI 加密留存。';
      $('btnClearPairKey').classList.remove('hidden');
    } else if (state.currentHasSavedPairKey && !state.clearPairKeyPending) {
      $('cfgPairKey').placeholder = profile?.pairKeyUnreadable ? '无法解密已存口令' : '已 DPAPI 加密保存短口令（留空沿用，输入新值覆盖）';
      $('pairKeyStatusHint').textContent = profile?.pairKeyUnreadable
        ? '无法解密已保存的短配对口令。留空保留原密文，输入新值可替换，也可手动清除。'
        : '当前方案已加密保存短配对口令，直接点击「启动虚拟 USB」即可连接远端探针。';
      $('btnClearPairKey').classList.remove('hidden');
    } else {
      $('cfgPairKey').placeholder = '输入 6–127 个 UTF-8 字节的口令（需与远端探针 wifi.txt 一致）';
      $('pairKeyStatusHint').textContent = '异地使用时探针无需插在本机：点「随机生成口令」→「复制远端 wifi.txt 模板」发给现场，本机直接启动即可。';
      $('btnClearPairKey').classList.add('hidden');
    }

    $('pairDerpSummaryTag').textContent = cfg.pairDerpHost || cfg.pairDerpPort !== 443 || cfg.pairStunPort !== 3478 || cfg.pairInsecure
      ? `${cfg.pairDerpHost || '官方'}:${cfg.pairDerpPort} · STUN ${cfg.pairStunPort}${cfg.pairInsecure ? ' (免校验)' : ''}`
      : '官方默认 DERP';
  }

  function buildLocalPreview(cfg) {
    const parts = ['.\\dap-usb.exe'];
    let stdinComment = '';
    if (cfg.mode === 'tailcat') {
      if (cfg.authMode === 'pair_key') {
        parts.push('-pair-key');
        if (cfg.pairDerpHost) parts.push('-derp-host', cfg.pairDerpHost);
        if (cfg.pairDerpPort && cfg.pairDerpPort !== 443) parts.push('-derp-port', String(cfg.pairDerpPort));
        if (cfg.pairStunPort !== 3478) parts.push('-stun-port', String(cfg.pairStunPort));
        if (cfg.pairInsecure) parts.push('-verify-cert=false');
        parts.push(`-gateway-portmap=${cfg.gatewayPortmap}`, `-allow-relay=${cfg.allowRelay}`);
        stdinComment = '   # 短配对口令通过 stdin 安全传入';
      } else {
        parts.push('-tailcat', `-gateway-portmap=${cfg.gatewayPortmap}`, `-allow-relay=${cfg.allowRelay}`);
        stdinComment = '   # 邀请码通过 stdin 传入';
      }
    } else if (cfg.mode === 'discover') {
      parts.push('-discover');
    } else {
      parts.push('-lan', cfg.lanHost || '<ESP32_IP>');
    }
    parts.push(
      '-port', String(cfg.port),
      '-listen', cfg.listen,
      '-usb-mode', cfg.usbMode,
      '-packet-size', String(cfg.packetSize),
      '-packet-count', String(cfg.packetCount),
      `-with-cdc=${cfg.withCDC}`,
      `-attach=${cfg.attach}`,
      `-auto-install-driver=${cfg.autoInstallDriver}`
    );
    if (cfg.usbipBin) {
      parts.push('-usbip-bin', cfg.usbipBin.includes(' ') ? `"${cfg.usbipBin}"` : cfg.usbipBin);
    }
    if (cfg.verbose) parts.push('-v');
    return parts.join(' ') + stdinComment;
  }

  function refreshPreviewAndTiles() {
    syncUSBModeUI();
    const cfg = readFormConfig();
    updateInviteHint(cfg);
    $('cmdPreview').textContent = buildLocalPreview(cfg);
    if (!state.status.running) {
      $('metricUSB').textContent = `${cfg.packetSize}B × ${cfg.packetCount}`;
      $('metricUSBSub').textContent = `${cfg.usbMode === 'hid' ? 'HID (CMSIS-DAP v1)' : 'WinUSB (CMSIS-DAP v2)'}${cfg.withCDC ? ' + CDC 串口' : ''}`;
    }
  }

  function writeFormConfig(cfg, hasSavedInvite = false, hasSavedPairKey = false, preserveTypedSecrets = false) {
    setSelectedMode(cfg.mode);
    if (!preserveTypedSecrets) {
      const effectiveAuth = cfg.authMode === 'invite' || (!cfg.authMode && hasSavedInvite && !hasSavedPairKey)
        ? 'invite'
        : 'pair_key';
      setSelectedAuthMode(effectiveAuth);
      $('cfgInvite').value = '';
      $('cfgInvite').type = 'password';
      $('btnToggleInvite').textContent = '显示';
      state.inviteRevealed = false;
      state.currentHasSavedInvite = !!hasSavedInvite;
      state.clearInvitePending = false;

      $('cfgPairKey').value = '';
      $('cfgPairKey').type = 'password';
      $('btnTogglePairKey').textContent = '显示';
      state.pairKeyRevealed = false;
      state.currentHasSavedPairKey = !!hasSavedPairKey;
      state.clearPairKeyPending = false;

      $('cfgPairDerpHost').value = cfg.pairDerpHost || '';
      $('cfgPairDerpPort').value = String(cfg.pairDerpPort || 443);
      $('cfgPairStunPort').value = String(cfg.pairStunPort ?? 3478);
      $('cfgPairVerifyCert').checked = !cfg.pairInsecure;
      $('pairDerpDetails').open = !!cfg.pairDerpHost;
    }
    $('cfgAllowRelay').checked = !!cfg.allowRelay;
    $('cfgGatewayPortmap').checked = !!cfg.gatewayPortmap;
    $('cfgLanHost').value = cfg.lanHost || '';
    $('cfgPort').value = String(cfg.port || 3240);
    $('cfgListen').value = cfg.listen || '127.0.0.1:3240';
    $('cfgUsbMode').value = cfg.usbMode === 'hid' ? 'hid' : 'winusb';
    $('cfgPacketSize').value = String(cfg.packetSize || 512);
    $('cfgPacketCount').value = String(cfg.packetCount || 8);
    $('cfgWithCDC').checked = cfg.withCDC !== false;
    $('cfgAttach').checked = cfg.attach !== false;
    $('cfgUsbipBin').value = cfg.usbipBin || '';
    $('cfgAutoInstall').checked = cfg.autoInstallDriver !== false;
    $('cfgVerbose').checked = !!cfg.verbose;
    refreshPreviewAndTiles();
  }

  function renderPresets() {
    const grid = $('presetGrid');
    grid.innerHTML = '';
    state.presets.forEach((p) => {
      const btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'preset-btn' + (state.activePresetId === p.id ? ' active' : '');
      btn.innerHTML = `<div class="preset-top"><span></span><span class="preset-tag"></span></div><div class="preset-desc"></div>`;
      btn.querySelector('.preset-top span').textContent = p.name;
      btn.querySelector('.preset-tag').textContent = p.tag;
      btn.querySelector('.preset-desc').textContent = p.description;
      btn.addEventListener('click', () => {
        state.activePresetId = p.id;
        writeFormConfig(p.config, state.currentHasSavedInvite, state.currentHasSavedPairKey, true);
        renderPresets();
        toast(`已套用预设：${p.name}`, 'ok');
      });
      grid.appendChild(btn);
    });
  }

  function renderProfiles(loadActiveForm = false) {
    const sel = $('profileSelect');
    sel.innerHTML = '';
    state.profileState.profiles.forEach((p) => {
      const opt = document.createElement('option');
      opt.value = p.id;
      opt.textContent = (p.inviteUnreadable || p.pairKeyUnreadable)
        ? `${p.name}（凭据无法解密）`
        : (p.hasInvite || p.hasPairKey) ? `${p.name} ●` : p.name;
      if (p.id === state.profileState.activeId) opt.selected = true;
      sel.appendChild(opt);
    });
    $('configPathHint').textContent = state.profileState.configPath || '';
    applyTheme(state.profileState.theme);
    if (loadActiveForm) {
      const cur = currentProfile();
      if (cur) {
        state.activePresetId = null;
        writeFormConfig(cur.config, cur.hasInvite, cur.hasPairKey, false);
        renderPresets();
      }
    }
  }

  function drawSparkline(samples) {
    const svg = $('rttSpark');
    svg.innerHTML = '';
    if (!samples || samples.length === 0) return;
    const vals = samples.map((s) => s.ms);
    const min = Math.min(...vals, 0);
    const max = Math.max(...vals, min + 10);
    const w = 140;
    const h = 34;
    const pts = samples.map((s, i) => {
      const x = samples.length === 1 ? w : (i / (samples.length - 1)) * w;
      const y = h - 4 - ((s.ms - min) / (max - min)) * (h - 8);
      return `${x.toFixed(1)},${y.toFixed(1)}`;
    });
    const last = samples[samples.length - 1];
    const color = last.mode === 'relay' ? '#f59e0b' : '#10b981';
    const ns = 'http://www.w3.org/2000/svg';
    const poly = document.createElementNS(ns, 'polyline');
    poly.setAttribute('fill', 'none');
    poly.setAttribute('stroke', color);
    poly.setAttribute('stroke-width', '2');
    poly.setAttribute('stroke-linejoin', 'round');
    poly.setAttribute('points', pts.join(' '));
    svg.appendChild(poly);
  }

  function formatDuration(sec) {
    if (sec < 0) sec = 0;
    const h = Math.floor(sec / 3600);
    const m = Math.floor((sec % 3600) / 60);
    const s = sec % 60;
    const pad = (n) => String(n).padStart(2, '0');
    return h > 0 ? `${h}:${pad(m)}:${pad(s)}` : `${pad(m)}:${pad(s)}`;
  }

  function renderStatus(st) {
    state.status = st;
    const pill = $('statusPill');
    const btn = $('btnToggleBridge');
    pill.className = 'status-pill';

    let label = '未连接';
    let cls = 'idle';
    if (st.state === 'starting') { label = '正在启动...'; cls = 'info'; }
    else if (st.state === 'waiting_direct') { label = '等待 P2P 直连打洞...'; cls = 'info'; }
    else if (st.state === 'listening') { label = '监听中，等待挂载...'; cls = 'info'; }
    else if (st.state === 'stopping') { label = '正在停止并卸载...'; cls = 'warn'; }
    else if (st.state === 'error') { label = '异常断开'; cls = 'err'; }
    else if (st.state === 'attached') {
      if (st.pathMode === 'reconnecting') { label = '已挂载 · 自动重连探针中...'; cls = 'warn'; }
      else if (!st.probeConnected) { label = '已挂载 · 连接探针中...'; cls = 'info'; }
      else if (st.pathMode === 'direct') { label = '已挂载 · P2P UDP 直连'; cls = 'ok'; }
      else if (st.pathMode === 'relay') { label = '已挂载 · DERP 中继'; cls = 'warn'; }
      else if (st.pathMode === 'lan') { label = '已挂载 · 局域网直连'; cls = 'ok'; }
      else { label = '已挂载 · 探针已就绪'; cls = 'ok'; }
    }
    pill.classList.add(cls);
    $('statusText').textContent = label;

    if (st.running) {
      btn.textContent = st.state === 'stopping' ? '停止中...' : '停止并卸载';
      btn.className = 'btn danger lg';
      btn.disabled = st.state === 'stopping';
      $('topbarMeta').textContent = `PID ${st.pid} · 监听 ${st.listenAddr || '127.0.0.1:3240'}${st.boardName ? ' · ' + st.boardName : ''}`;
    } else {
      btn.textContent = '启动虚拟 USB';
      btn.className = 'btn primary lg';
      btn.disabled = false;
      $('topbarMeta').textContent = st.lastError && st.state === 'error'
        ? st.lastError
        : '就绪 · 虚拟探针序列号 ESP32S3-NET-0001';
    }

    const mp = $('metricPath');
    mp.className = 'metric-value';
    if (!st.probeConnected && st.state === 'attached' && st.pathMode !== 'reconnecting') { mp.textContent = '连接探针中'; mp.classList.add('info'); }
    else if (st.pathMode === 'direct') { mp.textContent = 'P2P UDP 直连'; mp.classList.add('ok'); }
    else if (st.pathMode === 'relay') { mp.textContent = 'DERP 中继'; mp.classList.add('warn'); }
    else if (st.pathMode === 'lan') { mp.textContent = '局域网 TCP'; mp.classList.add('info'); }
    else if (st.pathMode === 'reconnecting') { mp.textContent = '自动重连中'; mp.classList.add('warn'); }
    else if (st.pathMode === 'waiting') { mp.textContent = '打洞探测中'; mp.classList.add('info'); }
    else if (st.probeConnected) { mp.textContent = '隧道已连接'; mp.classList.add('ok'); }
    else { mp.textContent = '—'; }

    $('metricEndpoint').textContent = st.pathEndpoint || st.lastWaitInfo || (st.running ? '等待对端探测...' : '尚未建立连接');
    if (st.lastRttMs !== null && st.lastRttMs !== undefined) {
      $('metricRtt').textContent = st.lastRttMs < 10 ? `${st.lastRttMs.toFixed(1)} ms` : `${Math.round(st.lastRttMs)} ms`;
    } else {
      $('metricRtt').textContent = '—';
    }
    $('metricRttCount').textContent = st.rttHistory && st.rttHistory.length ? `${st.rttHistory.length} 点` : '';
    drawSparkline(st.rttHistory || []);
    $('metricPortmap').textContent = st.portmapInfo ? `网关映射：${st.portmapInfo}` : '网关映射：未上报';

    if (st.running && st.probeConnected && st.negotiatedSize > 0) {
      $('metricUSB').textContent = `${st.negotiatedSize}B × ${st.negotiatedCount}`;
      $('metricUSBSub').textContent = `${st.usbMode === 'hid' ? 'HID v1' : 'WinUSB v2'}${st.withCDC ? ' + CDC 串口' : ''}（已协商）`;
    } else {
      const cfg = readFormConfig();
      $('metricUSB').textContent = `${cfg.packetSize}B × ${cfg.packetCount}`;
      $('metricUSBSub').textContent = `${cfg.usbMode === 'hid' ? 'HID (CMSIS-DAP v1)' : 'WinUSB (CMSIS-DAP v2)'}${cfg.withCDC ? ' + CDC 串口' : ''}`;
    }
    $('metricSerial').textContent = st.virtualSerial || 'ESP32S3-NET-0001';
    updateUptime();
  }

  function updateUptime() {
    const st = state.status;
    if (st.running && st.startedAtUnix > 0) {
      const elapsed = Math.floor(Date.now() / 1000) - st.startedAtUnix;
      $('metricUptime').textContent = `已运行 ${formatDuration(elapsed)}`;
    } else {
      $('metricUptime').textContent = st.exitCode !== null && st.exitCode !== undefined
        ? `上次退出码 ${st.exitCode}`
        : '未运行';
    }
  }

  function matchesLogFilter(entry) {
    const lvl = $('logLevelFilter').value;
    if (lvl !== 'all' && entry.level !== lvl) return false;
    const kw = $('logSearch').value.trim().toLowerCase();
    if (kw && !entry.text.toLowerCase().includes(kw)) return false;
    return true;
  }

  function makeLogEl(entry) {
    const row = document.createElement('div');
    row.className = `log-line ${entry.level || 'info'}`;
    const ts = document.createElement('span');
    ts.className = 'ts';
    ts.textContent = entry.time;
    row.appendChild(ts);
    row.appendChild(document.createTextNode(entry.text));
    return row;
  }

  function renderAllLogs() {
    const body = $('logBody');
    body.innerHTML = '';
    const frag = document.createDocumentFragment();
    let shown = 0;
    state.logs.forEach((e) => {
      if (matchesLogFilter(e)) {
        frag.appendChild(makeLogEl(e));
        shown++;
      }
    });
    body.appendChild(frag);
    $('logCount').textContent = shown === state.logs.length ? `${state.logs.length} 行` : `${shown} / ${state.logs.length} 行`;
    if ($('logAutoScroll').checked) body.scrollTop = body.scrollHeight;
  }

  function appendLog(entry) {
    state.logs.push(entry);
    if (state.logs.length > 1500) state.logs.shift();
    if (matchesLogFilter(entry)) {
      const body = $('logBody');
      body.appendChild(makeLogEl(entry));
      if (body.childElementCount > 1500) body.firstChild.remove();
      if ($('logAutoScroll').checked) body.scrollTop = body.scrollHeight;
    }
    $('logCount').textContent = `${state.logs.length} 行`;
  }

  function connectSSE() {
    if (state.sse) state.sse.close();
    const es = new EventSource('/api/events');
    state.sse = es;
    es.onmessage = (ev) => {
      try {
        const msg = JSON.parse(ev.data);
        if (msg.type === 'status' && msg.status) renderStatus(msg.status);
        else if (msg.type === 'log' && msg.log) appendLog(msg.log);
        else if (msg.type === 'clear') { state.logs = []; renderAllLogs(); }
      } catch (_) {}
    };
    es.onerror = () => {
      es.close();
      setTimeout(connectSSE, 2000);
    };
  }

  function setPill(id, text, cls) {
    const el = $(id);
    el.textContent = text;
    el.className = `pill ${cls}`;
  }

  function populateDrives(drives) {
    const sel = $('probeDriveSelect');
    const prev = sel.value;
    sel.innerHTML = '';
    if (!drives || drives.length === 0) {
      const opt = document.createElement('option');
      opt.value = '';
      opt.textContent = '未检测到可移动 U 盘（请插上探针物理 USB）';
      sel.appendChild(opt);
      $('driveStatusHint').textContent = '未发现可移动磁盘。连接 ESP32-S3 物理 USB 后点击「刷新盘符」。';
      return;
    }
    drives.forEach((d) => {
      const opt = document.createElement('option');
      opt.value = d.drive;
      const tags = [];
      if (d.hasTailcat) tags.push('TAILCAT.TXT');
      if (d.hasWifi) tags.push('wifi.txt');
      if (d.hasLed) tags.push('led.txt');
      if (d.hasDetails) tags.push('DETAILS.TXT');
      opt.textContent = `${d.drive} ${d.label ? '[' + d.label + '] ' : ''}${tags.length ? '(' + tags.join(', ') + ')' : ''}`;
      if (d.drive === prev) opt.selected = true;
      sel.appendChild(opt);
    });
    if (!sel.value) sel.selectedIndex = 0;
    const first = drives.find((d) => d.drive === sel.value) || drives[0];
    $('driveStatusHint').textContent = first.isLikely
      ? `已定位疑似 DAPLink U 盘：${first.drive}，可独立读写 wifi.txt、led.txt 或导入 TAILCAT.TXT。`
      : `当前选中可移动磁盘 ${first.drive}，请确认它是 ESP32-S3 DAPLink U 盘后再写入。`;
  }

  function renderDiag(d) {
    state.diag = d;
    $('diagTimestamp').textContent = `最近检测时间：${d.checkedAt}`;

    if (d.bridgeFound) {
      setPill('diagBridgePill', '正常', 'ok');
      $('diagBridgeInfo').textContent = `${d.bridgePath}  (SHA-256: ${d.bridgeSha256Short}...)`;
    } else {
      setPill('diagBridgePill', '缺失', 'err');
      $('diagBridgeInfo').textContent = '未找到同目录 dap-usb.exe';
    }

    if (d.usbipFound) {
      setPill('diagUsbipPill', '已安装', 'ok');
      $('diagUsbipInfo').textContent = d.usbipPath;
    } else {
      setPill('diagUsbipPill', '未安装', 'err');
      $('diagUsbipInfo').textContent = d.usbipError || '未找到 usbip.exe';
    }

    if (d.firewallOk) {
      setPill('diagFwPill', '已放行', 'ok');
    } else {
      setPill('diagFwPill', '未放行', 'warn');
    }
    $('diagFwInfo').textContent = d.firewallNote || '—';

    if (d.tunActive) {
      setPill('diagTunPill', '检测到 TUN', 'warn');
      $('diagTunInfo').textContent = d.tunWarning;
      $('tunBannerText').textContent = d.tunWarning;
      $('tunBanner').classList.remove('hidden');
    } else {
      setPill('diagTunPill', '物理直出', 'ok');
      const r0 = d.routes && d.routes[0];
      $('diagTunInfo').textContent = r0
        ? `默认路由：${r0.interfaceAlias} → ${r0.nextHop} (Metric ${r0.routeMetric + r0.interfaceMetric})`
        : '未检测到默认路由';
      $('tunBanner').classList.add('hidden');
    }

    const hasAlert = !d.bridgeFound || !d.usbipFound || !d.firewallOk || d.tunActive;
    $('diagAlertBadge').classList.toggle('hidden', !hasAlert);

    const portsBox = $('diagPortsList');
    portsBox.innerHTML = '';
    if (!d.usbipPorts || d.usbipPorts.length === 0) {
      portsBox.textContent = '当前没有已挂载的虚拟 USB 端口。';
    } else {
      d.usbipPorts.forEach((p) => {
        const row = document.createElement('div');
        row.className = 'list-row';
        const txt = document.createElement('span');
        txt.className = 'mono';
        txt.style.fontSize = '11px';
        txt.textContent = p.detail;
        const btn = document.createElement('button');
        btn.className = 'btn ghost xs danger-text';
        btn.textContent = `卸载 Port ${p.port}`;
        btn.addEventListener('click', () => detachPort(p.port, false));
        row.appendChild(txt);
        row.appendChild(btn);
        portsBox.appendChild(row);
      });
    }

    const serBox = $('diagSerialList');
    serBox.innerHTML = '';
    if (!d.serialPorts || d.serialPorts.length === 0) {
      serBox.textContent = '无可用 COM 串口';
    } else {
      d.serialPorts.forEach((s) => {
        const row = document.createElement('div');
        row.className = 'list-row';
        const idEl = document.createElement('span');
        idEl.className = 'mono';
        idEl.textContent = s.deviceId;
        const nm = document.createElement('span');
        nm.className = 'muted';
        nm.textContent = s.name;
        row.appendChild(idEl);
        row.appendChild(nm);
        serBox.appendChild(row);
      });
    }

    const rtBox = $('diagRouteList');
    rtBox.innerHTML = '';
    if (!d.routes || d.routes.length === 0) {
      rtBox.textContent = '无默认 IPv4 路由';
    } else {
      d.routes.forEach((r) => {
        const row = document.createElement('div');
        row.className = 'list-row';
        const left = document.createElement('span');
        left.textContent = `${r.interfaceAlias}${r.isTun ? ' [TUN]' : ''}`;
        if (r.isTun) left.style.color = 'var(--warn)';
        const right = document.createElement('span');
        right.className = 'mono muted';
        right.textContent = `${r.nextHop} · metric=${r.routeMetric}/${r.interfaceMetric}`;
        row.appendChild(left);
        row.appendChild(right);
        rtBox.appendChild(row);
      });
    }

    populateDrives(d.probeDrives || []);
  }

  async function runDiag(silent = false) {
    try {
      const usbipBin = encodeURIComponent($('cfgUsbipBin').value.trim());
      const res = await api(`/api/diag?usbipBin=${usbipBin}`);
      renderDiag(res.diag);
      if (!silent) toast('环境自检完成', 'ok');
    } catch (e) {
      if (!silent) toast(e.message, 'err');
    }
  }

  async function detachPort(port, allLocal) {
    try {
      const res = await api('/api/usbip/detach', {
        method: 'POST',
        body: { port, allLocal, usbipBin: $('cfgUsbipBin').value.trim() },
      });
      const list = res.detached || [];
      toast(list.length ? `已卸载端口：${list.join(', ')}` : '没有需要清理的本机残留端口', 'ok');
      await runDiag(true);
    } catch (e) {
      toast(e.message, 'err');
    }
  }

  async function scanLAN(targetListId) {
    const box = $(targetListId);
    box.textContent = '正在广播扫描 UDP 3249...';
    try {
      const res = await api('/api/discover', { method: 'POST' });
      box.innerHTML = '';
      if (!res.probes || res.probes.length === 0) {
        box.textContent = '未发现局域网 ESP32-S3 探针（请确认在同一网段且探针已连 Wi-Fi）。';
        return;
      }
      res.probes.forEach((p) => {
        const row = document.createElement('div');
        row.className = 'list-row';
        const info = document.createElement('span');
        info.className = 'mono';
        info.textContent = `${p.name || 'ESP32S3'} · ${p.ip}:${p.port}${p.tailcat_ready ? ' [Tailcat就绪]' : ''}`;
        const pick = document.createElement('button');
        pick.type = 'button';
        pick.className = 'btn primary xs';
        pick.textContent = '使用此 IP';
        pick.addEventListener('click', () => {
          setSelectedMode('lan');
          $('cfgLanHost').value = p.ip;
          $('cfgPort').value = String(p.port || 3240);
          refreshPreviewAndTiles();
          toast(`已选中局域网探针 ${p.ip}:${p.port}`, 'ok');
        });
        row.appendChild(info);
        row.appendChild(pick);
        box.appendChild(row);
      });
    } catch (e) {
      box.textContent = e.message;
      toast(e.message, 'err');
    }
  }

  async function importInviteFromDrive(explicitDrive) {
    try {
      let drive = explicitDrive;
      if (!drive) {
        const dRes = await api('/api/probe/drives');
        populateDrives(dRes.drives || []);
        const match = (dRes.drives || []).find((d) => d.hasTailcat);
        if (!match) throw new Error('未在可移动 U 盘中检测到 TAILCAT.TXT（请先插上探针物理 USB）');
        drive = match.drive;
      }
      const res = await api(`/api/probe/invite?drive=${encodeURIComponent(drive)}`);
      $('cfgInvite').value = res.invite;
      state.clearInvitePending = false;
      setSelectedMode('tailcat');
      setSelectedAuthMode('invite');
      refreshPreviewAndTiles();
      toast(`已从 ${drive}\\TAILCAT.TXT 导入邀请码（点击「保存」可加密留存）`, 'ok');
    } catch (e) {
      toast(e.message, 'err');
    }
  }

  async function loadWifiFromDrive() {
    const drive = $('probeDriveSelect').value;
    if (!drive) { toast('请先选择探针 U 盘盘符', 'warn'); return; }
    try {
      const res = await api(`/api/probe/wifi?drive=${encodeURIComponent(drive)}`);
      const w = res.wifi;
      $('wifiSsid').value = w.ssid || '';
      $('wifiPass').value = '';
      $('wifiKeepPass').checked = !!w.hasPass;
      $('wifiPass').placeholder = w.hasPass
        ? '已存在密码（留空并勾选保留则不改动）'
        : '输入 Wi-Fi 密码';
      $('wifiPairKey').value = '';
      $('wifiPairKey').type = 'password';
      $('btnToggleWifiPairKey').textContent = '显示';
      $('wifiKeepPairKey').checked = !!w.hasPairKey;
      $('wifiPairKey').placeholder = w.hasPairKey
        ? '已存在短配对口令（留空并勾选保留则不改动）'
        : '设置 6–127 个 UTF-8 字节的口令，电脑输入相同口令即可配对';
      $('wifiTailcat').checked = w.tailcat !== false;
      $('wifiDerpHost').value = w.derpHost || '';
      $('wifiDerpIp').value = w.derpIp || '';
      $('wifiDerpPort').value = String(w.derpPort || 443);
      $('wifiStunPort').value = String(w.stunPort ?? 3478);
      $('wifiVerifyCert').checked = w.verifyCert !== false;
      $('wifiPortmap').value = w.portmap || 'discover';
      $('wifiSntp').value = w.sntp || '';
      const hiddenTags = [];
      if (w.hasPass) hiddenTags.push('原密码已隐藏保护');
      if (w.hasPairKey) hiddenTags.push('已配置 pair_key 短口令');
      $('wifiSaveHint').textContent = w.exists
        ? `已读取 ${drive}\\wifi.txt${hiddenTags.length ? '（' + hiddenTags.join('，') + '）' : ''}。`
        : `${drive}\\wifi.txt 尚不存在，填写后点击「写入 wifi.txt」新建。`;
      toast(`已读取 ${drive}\\wifi.txt`, 'ok');
    } catch (e) {
      toast(e.message, 'err');
    }
  }

  async function saveWifiToDrive() {
    const drive = $('probeDriveSelect').value;
    if (!drive) { toast('请先选择探针 U 盘盘符', 'warn'); return; }
    const typedWifiPairKey = normalizePairKey($('wifiPairKey').value);
    const issue = typedWifiPairKey && pairKeyError(typedWifiPairKey);
    if (issue) {
      toast(issue, 'warn');
      return;
    }
    const wifi = {
      ssid: $('wifiSsid').value,
      pass: $('wifiPass').value,
      keepExistingPass: $('wifiKeepPass').checked,
      pairKey: typedWifiPairKey,
      keepExistingPairKey: $('wifiKeepPairKey').checked,
      tailcat: $('wifiTailcat').checked,
      derpHost: $('wifiDerpHost').value.trim(),
      derpIp: $('wifiDerpIp').value.trim(),
      derpPort: parseInt($('wifiDerpPort').value, 10) || 443,
      stunPort: parseInt($('wifiStunPort').value, 10),
      verifyCert: $('wifiVerifyCert').checked,
      portmap: $('wifiPortmap').value,
      sntp: $('wifiSntp').value.trim(),
    };
    if (Number.isNaN(wifi.stunPort)) wifi.stunPort = 3478;
    try {
      await api('/api/probe/wifi', { method: 'POST', body: { drive, wifi } });
      $('wifiPass').value = '';
      $('wifiKeepPass').checked = true;
      if (typedWifiPairKey) {
        $('cfgPairKey').value = typedWifiPairKey;
        $('cfgPairDerpHost').value = wifi.derpHost || '';
        $('cfgPairDerpPort').value = String(wifi.derpPort || 443);
        $('cfgPairStunPort').value = String(wifi.stunPort ?? 3478);
        $('cfgPairVerifyCert').checked = wifi.verifyCert !== false;
        $('pairDerpDetails').open = !!wifi.derpHost;
        state.clearPairKeyPending = false;
        setSelectedMode('tailcat');
        setSelectedAuthMode('pair_key');
        refreshPreviewAndTiles();
        $('wifiPairKey').value = '';
        $('wifiKeepPairKey').checked = true;
      }
      $('wifiSaveHint').textContent = `已成功写入并刷新 ${drive}\\wifi.txt！请按一次 ESP32-S3 的 RESET 键使新配置生效${typedWifiPairKey ? '（短口令已自动同步到「远程连接与参数」页）' : ''}。`;
      toast(`已写入 ${drive}\\wifi.txt，请按探针 RESET 键`, 'ok');
    } catch (e) {
      toast(e.message, 'err');
    }
  }

  function readFormLedConfig() {
    let brightness = parseInt($('wifiLedBrightness').value, 10);
    if (Number.isNaN(brightness)) brightness = 25;
    return {
      brightness,
      usb: ($('wifiLedUsb').value || LED_PRESETS.default.usb).toUpperCase(),
      wifi: ($('wifiLedWifi').value || LED_PRESETS.default.wifi).toUpperCase(),
      ready: ($('wifiLedReady').value || LED_PRESETS.default.ready).toUpperCase(),
      linked: ($('wifiLedLinked').value || LED_PRESETS.default.linked).toUpperCase(),
      debug: ($('wifiLedDebug').value || LED_PRESETS.default.debug).toUpperCase(),
      prog: ($('wifiLedProg').value || LED_PRESETS.default.prog).toUpperCase(),
      error: ($('wifiLedError').value || LED_PRESETS.default.error).toUpperCase(),
    };
  }

  async function loadLedFromDrive() {
    const drive = $('probeDriveSelect').value;
    if (!drive) { toast('请先选择探针 U 盘盘符', 'warn'); return; }
    try {
      const res = await api(`/api/probe/led?drive=${encodeURIComponent(drive)}`);
      const l = res.led;
      $('wifiLedBrightness').value = String(l.brightness ?? 25);
      $('wifiLedUsb').value = (l.usb || LED_PRESETS.default.usb).toUpperCase();
      $('wifiLedWifi').value = (l.wifi || LED_PRESETS.default.wifi).toUpperCase();
      $('wifiLedReady').value = (l.ready || LED_PRESETS.default.ready).toUpperCase();
      $('wifiLedLinked').value = (l.linked || LED_PRESETS.default.linked).toUpperCase();
      $('wifiLedDebug').value = (l.debug || LED_PRESETS.default.debug).toUpperCase();
      $('wifiLedProg').value = (l.prog || LED_PRESETS.default.prog).toUpperCase();
      $('wifiLedError').value = (l.error || LED_PRESETS.default.error).toUpperCase();
      syncLedSwatchesUI();
      $('ledSaveHint').textContent = l.exists
        ? `已读取 ${drive}\\led.txt（亮度 ${l.brightness ?? 25}%）。`
        : `${drive}\\led.txt 尚不存在，已加载默认配色，点击「写入 led.txt」即可生成。`;
      toast(`已读取 ${drive}\\led.txt`, 'ok');
    } catch (e) {
      toast(e.message, 'err');
    }
  }

  async function saveLedToDrive() {
    const drive = $('probeDriveSelect').value;
    if (!drive) { toast('请先选择探针 U 盘盘符', 'warn'); return; }
    try {
      const led = readFormLedConfig();
      await api('/api/probe/led', { method: 'POST', body: { drive, led } });
      $('ledSaveHint').textContent = `已成功写入并刷新 ${drive}\\led.txt！请按一次 ESP32-S3 的 RESET 键使新灯色生效。`;
      toast(`已写入 ${drive}\\led.txt，请按探针 RESET 键`, 'ok');
      const r = await api('/api/probe/drives').catch(() => null);
      if (r && r.drives) populateDrives(r.drives);
    } catch (e) {
      toast(e.message, 'err');
    }
  }

  function switchTab(tab) {
    document.querySelectorAll('#nav .nav-item').forEach((b) => {
      b.classList.toggle('active', b.dataset.tab === tab);
    });
    document.querySelectorAll('.tab-pane').forEach((p) => {
      p.classList.toggle('active', p.id === `tab-${tab}`);
    });
    if (tab === 'diag') runDiag(true);
    if (tab === 'probe') {
      api('/api/probe/drives').then((r) => populateDrives(r.drives || [])).catch(() => {});
    }
  }

  function bindEvents() {
    document.querySelectorAll('#nav .nav-item').forEach((b) => {
      b.addEventListener('click', () => switchTab(b.dataset.tab));
    });

    document.querySelectorAll('#modeSegment .seg-btn').forEach((b) => {
      b.addEventListener('click', () => {
        setSelectedMode(b.dataset.mode);
        state.activePresetId = null;
        renderPresets();
        refreshPreviewAndTiles();
      });
    });

    document.querySelectorAll('#authModeSegment .seg-btn').forEach((b) => {
      b.addEventListener('click', () => {
        setSelectedAuthMode(b.dataset.auth);
        refreshPreviewAndTiles();
      });
    });

    [
      'cfgInvite', 'cfgPairKey', 'cfgPairDerpHost', 'cfgPairDerpPort',
      'cfgPairStunPort', 'cfgPairVerifyCert', 'cfgAllowRelay', 'cfgGatewayPortmap',
      'cfgLanHost', 'cfgPort', 'cfgListen', 'cfgUsbMode', 'cfgPacketSize',
      'cfgPacketCount', 'cfgWithCDC', 'cfgAttach', 'cfgUsbipBin', 'cfgAutoInstall',
      'cfgVerbose',
    ].forEach((id) => {
      $(id).addEventListener('input', refreshPreviewAndTiles);
      $(id).addEventListener('change', refreshPreviewAndTiles);
    });

    document.querySelectorAll('#pktSizeChips .chip').forEach((c) => {
      c.addEventListener('click', () => {
        $('cfgPacketSize').value = c.dataset.size;
        refreshPreviewAndTiles();
      });
    });
    document.querySelectorAll('#pktCountChips .chip').forEach((c) => {
      c.addEventListener('click', () => {
        $('cfgPacketCount').value = c.dataset.cnt;
        refreshPreviewAndTiles();
      });
    });

    $('btnToggleInvite').addEventListener('click', async () => {
      const inp = $('cfgInvite');
      if (inp.type === 'password') {
        if (!inp.value && state.currentHasSavedInvite && !state.clearInvitePending) {
          try {
            const res = await api('/api/profiles/reveal-invite', {
              method: 'POST',
              body: { id: state.profileState.activeId },
            });
            if (res.hasInvite) inp.value = res.invite;
          } catch (e) { toast(e.message, 'err'); return; }
        }
        inp.type = 'text';
        $('btnToggleInvite').textContent = '隐藏';
      } else {
        inp.type = 'password';
        $('btnToggleInvite').textContent = '显示';
      }
    });

    $('btnClearInvite').addEventListener('click', () => {
      $('cfgInvite').value = '';
      state.clearInvitePending = true;
      refreshPreviewAndTiles();
      toast('已标记清除邀请码（点击「保存」生效）', 'warn');
    });

    $('btnTogglePairKey').addEventListener('click', async () => {
      const inp = $('cfgPairKey');
      if (inp.type === 'password') {
        if (!inp.value && state.currentHasSavedPairKey && !state.clearPairKeyPending) {
          try {
            const res = await api('/api/profiles/reveal-pair-key', {
              method: 'POST',
              body: { id: state.profileState.activeId },
            });
            if (res.hasPairKey) inp.value = res.pairKey;
          } catch (e) { toast(e.message, 'err'); return; }
        }
        inp.type = 'text';
        $('btnTogglePairKey').textContent = '隐藏';
      } else {
        inp.type = 'password';
        $('btnTogglePairKey').textContent = '显示';
      }
    });

    $('btnGenPairKey').addEventListener('click', () => {
      const pk = generateReadablePairKey();
      $('cfgPairKey').value = pk;
      $('cfgPairKey').type = 'text';
      $('btnTogglePairKey').textContent = '隐藏';
      state.clearPairKeyPending = false;
      refreshPreviewAndTiles();
      toast('已生成随机短口令（可点「复制远端 wifi.txt 模板」发给现场，点左侧「保存」加密留存）', 'ok');
    });

    $('btnCopyRemoteWifi').addEventListener('click', async () => {
      const cfg = readFormConfig();
      let pk = cfg.pairKey;
      if (!pk && state.currentHasSavedPairKey && !state.clearPairKeyPending) {
        try {
          const res = await api('/api/profiles/reveal-pair-key', {
            method: 'POST',
            body: { id: state.profileState.activeId },
          });
          if (!res.hasPairKey) throw new Error('无法读取已保存的口令，请重新输入');
          pk = normalizePairKey(res.pairKey);
        } catch (e) { toast(e.message, 'err'); return; }
      }
      if (!pk) {
        pk = generateReadablePairKey();
        $('cfgPairKey').value = pk;
        $('cfgPairKey').type = 'text';
        $('btnTogglePairKey').textContent = '隐藏';
        state.clearPairKeyPending = false;
        refreshPreviewAndTiles();
      }
      const issue = pairKeyError(pk);
      if (issue || /[ \t\r\n]/.test(cfg.pairDerpHost)) {
        toast(issue || 'DERP 主机名不能包含空白字符', 'warn');
        return;
      }
      const lines = [
        '# 放入远端 ESP32-S3 DAPLink U 盘根目录保存为 wifi.txt，按一次 RESET 键即可上线',
        'ssid=请改为现场2.4G_WiFi名称',
        'pass=请改为现场WiFi密码',
        'tailcat=1',
        'portmap=lease',
        `pair_key=${pk}`,
      ];
      if (cfg.pairDerpHost) lines.push(`derp_host=${cfg.pairDerpHost}`);
      lines.push(`derp_port=${cfg.pairDerpPort}`, `stun_port=${cfg.pairStunPort}`, `verify_cert=${cfg.pairInsecure ? 0 : 1}`);
      await navigator.clipboard.writeText(lines.join('\r\n') + '\r\n');
      toast('已复制远端 wifi.txt 模板！请现场人员填好 Wi-Fi 后放入探针 U 盘，按 RESET 生效。', 'ok');
    });

    $('btnClearPairKey').addEventListener('click', () => {
      $('cfgPairKey').value = '';
      state.clearPairKeyPending = true;
      refreshPreviewAndTiles();
      toast('已标记清除短配对口令（点击「保存」生效）', 'warn');
    });

    $('btnPairDefaultDerp').addEventListener('click', () => {
      $('cfgPairDerpHost').value = '';
      $('cfgPairDerpPort').value = '443';
      $('cfgPairStunPort').value = '3478';
      $('cfgPairVerifyCert').checked = true;
      refreshPreviewAndTiles();
      toast('已切换为官方默认 DERP', 'info');
    });

    $('btnPairCustomDerpTpl').addEventListener('click', () => {
      $('cfgPairDerpPort').value = '14443';
      $('cfgPairStunPort').value = '13478';
      $('cfgPairVerifyCert').checked = false;
      $('cfgPairDerpHost').focus();
      refreshPreviewAndTiles();
      toast('已填入自建 DERP 常用端口模板，请补充云服务器域名或 IP（须与远端探针 wifi.txt 一致）', 'info');
    });

    $('btnImportInvite').addEventListener('click', () => importInviteFromDrive(''));
    $('btnLoadInviteToCfg').addEventListener('click', async () => {
      const d = $('probeDriveSelect').value;
      if (!d) { toast('请先选择探针 U 盘盘符', 'warn'); return; }
      await importInviteFromDrive(d);
      switchTab('connect');
    });

    $('btnToggleBridge').addEventListener('click', async () => {
      if (state.status.running) {
        try {
          await api('/api/bridge/stop', { method: 'POST' });
        } catch (e) { toast(e.message, 'err'); }
        return;
      }
      try {
        const cfg = readFormConfig();
        checkFormConfig(cfg);
        const secretCleared = cfg.authMode === 'invite' ? state.clearInvitePending : state.clearPairKeyPending;
        const pid = secretCleared ? '' : state.profileState.activeId;
        const res = await api('/api/bridge/start', {
          method: 'POST',
          body: { profileId: pid, config: cfg },
        });
        renderStatus(res.status);
        toast('已启动 dap-usb.exe', 'ok');
      } catch (e) {
        toast(e.message, 'err');
      }
    });

    $('btnQuickDiag').addEventListener('click', () => {
      switchTab('diag');
      runDiag(false);
    });
    $('btnBannerRelay').addEventListener('click', () => {
      $('cfgAllowRelay').checked = true;
      refreshPreviewAndTiles();
      toast('已勾选「允许 DERP 中继兜底」', 'ok');
    });

    $('btnScanLan1').addEventListener('click', () => scanLAN('lanProbeList1'));
    $('btnScanLan2').addEventListener('click', () => scanLAN('lanProbeList2'));

    $('btnCopyCmd').addEventListener('click', async () => {
      try { checkFormConfig(readFormConfig()); } catch (e) { toast(e.message, 'warn'); return; }
      await navigator.clipboard.writeText($('cmdPreview').textContent);
      toast('已复制等效命令', 'ok');
    });
    $('btnCopyOcd').addEventListener('click', async () => {
      await navigator.clipboard.writeText($('ocdSample').textContent);
      toast('已复制 OpenOCD 命令', 'ok');
    });
    $('metricSerial').addEventListener('click', async () => {
      await navigator.clipboard.writeText($('metricSerial').textContent);
      toast('已复制虚拟探针序列号 ESP32S3-NET-0001', 'ok');
    });

    // Profiles
    $('profileSelect').addEventListener('change', async () => {
      try {
        const res = await api('/api/profiles/prefs', {
          method: 'POST',
          body: { activeId: $('profileSelect').value },
        });
        state.profileState = res.profiles;
        renderProfiles(true);
      } catch (e) {
        $('profileSelect').value = state.profileState.activeId;
        toast(e.message, 'err');
      }
    });

    $('btnSaveProfile').addEventListener('click', async () => {
      const cur = currentProfile();
      if (!cur) return;
      try {
        const cfg = readFormConfig();
        checkFormConfig(cfg);
        const res = await api('/api/profiles/save', {
          method: 'POST',
          body: {
            id: cur.id,
            name: cur.name,
            config: cfg,
            clearInvite: state.clearInvitePending,
            clearPairKey: state.clearPairKeyPending,
            setActive: true,
          },
        });
        state.profileState = res.profiles;
        renderProfiles(true);
        toast(`已保存方案：${cur.name}`, 'ok');
      } catch (e) { toast(e.message, 'err'); }
    });

    $('btnNewProfile').addEventListener('click', () => {
      $('newProfileName').value = '';
      $('profileModal').classList.remove('hidden');
      $('newProfileName').focus();
    });
    $('btnModalCancel').addEventListener('click', () => $('profileModal').classList.add('hidden'));
    $('btnModalConfirm').addEventListener('click', async () => {
      const name = $('newProfileName').value.trim();
      if (!name) { toast('请输入方案名称', 'warn'); return; }
      const id = 'p_' + Date.now().toString(36);
      try {
        const cfg = readFormConfig();
        // If user kept active profile's encrypted secrets without re-typing, copy them safely via reveal.
        if (!cfg.invite && state.currentHasSavedInvite && !state.clearInvitePending) {
          const rev = await api('/api/profiles/reveal-invite', {
            method: 'POST',
            body: { id: state.profileState.activeId },
          });
          if (rev.hasInvite) cfg.invite = rev.invite;
        }
        if (!cfg.pairKey && state.currentHasSavedPairKey && !state.clearPairKeyPending) {
          const revPk = await api('/api/profiles/reveal-pair-key', {
            method: 'POST',
            body: { id: state.profileState.activeId },
          });
          if (revPk.hasPairKey) cfg.pairKey = revPk.pairKey;
        }
        checkFormConfig(cfg);
        const res = await api('/api/profiles/save', {
          method: 'POST',
          body: { id, name, config: cfg, clearInvite: false, clearPairKey: false, setActive: true },
        });
        state.profileState = res.profiles;
        $('profileModal').classList.add('hidden');
        renderProfiles(true);
        toast(`已新建方案：${name}`, 'ok');
      } catch (e) { toast(e.message, 'err'); }
    });

    $('btnDelProfile').addEventListener('click', async () => {
      const cur = currentProfile();
      if (!cur) return;
      try {
        const res = await api('/api/profiles/delete', { method: 'POST', body: { id: cur.id } });
        state.profileState = res.profiles;
        renderProfiles(true);
        toast(`已删除方案：${cur.name}`, 'ok');
      } catch (e) { toast(e.message, 'err'); }
    });

    // Theme & quit
    $('btnTheme').addEventListener('click', async () => {
      const next = state.profileState.theme === 'dark' ? 'light' : 'dark';
      try {
        await api('/api/profiles/prefs', { method: 'POST', body: { theme: next } });
        applyTheme(next);
      } catch (e) { toast(e.message, 'err'); }
    });

    $('btnQuit').addEventListener('click', async () => {
      toast('正在停止桥接并退出...', 'warn');
      try { await api('/api/shutdown', { method: 'POST' }); } catch (_) {}
      setTimeout(() => window.close(), 350);
    });

    // Probe U-disk wifi.txt
    $('btnRefreshDrives').addEventListener('click', async () => {
      try {
        const r = await api('/api/probe/drives');
        populateDrives(r.drives || []);
        toast('盘符已刷新', 'ok');
      } catch (e) { toast(e.message, 'err'); }
    });
    $('btnLoadWifi').addEventListener('click', loadWifiFromDrive);
    $('btnWifiSave').addEventListener('click', saveWifiToDrive);
    $('btnLoadLedTop').addEventListener('click', loadLedFromDrive);
    $('btnLoadLed').addEventListener('click', loadLedFromDrive);
    $('btnLedSave').addEventListener('click', saveLedToDrive);
    $('btnCopyLedTxt').addEventListener('click', async () => {
      const l = readFormLedConfig();
      const txt = [
        '# ESP32-S3 DAPLink WS2812B 状态灯配置文件 (保存为 U 盘 led.txt，按 RESET 键生效)',
        '# 全局亮度: 0~100 (0 = 关闭状态灯，默认 25)',
        `brightness=${l.brightness}`,
        '',
        '# 各运行状态 RGB 颜色 (#RRGGBB)',
        `usb=${l.usb}`,
        `wifi=${l.wifi}`,
        `ready=${l.ready}`,
        `linked=${l.linked}`,
        `debug=${l.debug}`,
        `prog=${l.prog}`,
        `error=${l.error}`,
        '',
      ].join('\r\n');
      await navigator.clipboard.writeText(txt);
      toast('已复制 led.txt 配置内容', 'ok');
    });
    $('btnToggleWifiPass').addEventListener('click', () => {
      const inp = $('wifiPass');
      inp.type = inp.type === 'password' ? 'text' : 'password';
      $('btnToggleWifiPass').textContent = inp.type === 'password' ? '显示' : '隐藏';
    });
    $('btnToggleWifiPairKey').addEventListener('click', () => {
      const inp = $('wifiPairKey');
      inp.type = inp.type === 'password' ? 'text' : 'password';
      $('btnToggleWifiPairKey').textContent = inp.type === 'password' ? '显示' : '隐藏';
    });
    $('btnGenWifiPairKey').addEventListener('click', () => {
      const pk = generateReadablePairKey();
      $('wifiPairKey').value = pk;
      $('wifiPairKey').type = 'text';
      $('btnToggleWifiPairKey').textContent = '隐藏';
      toast('已生成短配对口令（点击「写入 wifi.txt」保存后将自动同步到远程连接页）', 'info');
    });
    $('btnSyncPairKeyToConnect').addEventListener('click', () => {
      const pk = normalizePairKey($('wifiPairKey').value);
      const issue = pairKeyError(pk);
      if (issue) {
        toast(issue, 'warn');
        return;
      }
      $('cfgPairKey').value = pk;
      $('cfgPairDerpHost').value = $('wifiDerpHost').value.trim();
      $('cfgPairDerpPort').value = String(parseInt($('wifiDerpPort').value, 10) || 443);
      const sp = parseInt($('wifiStunPort').value, 10);
      $('cfgPairStunPort').value = String(Number.isNaN(sp) ? 3478 : sp);
      $('cfgPairVerifyCert').checked = $('wifiVerifyCert').checked;
      $('pairDerpDetails').open = !!$('cfgPairDerpHost').value;
      state.clearPairKeyPending = false;
      setSelectedMode('tailcat');
      setSelectedAuthMode('pair_key');
      refreshPreviewAndTiles();
      switchTab('connect');
      toast('已同步短配对口令与 DERP 参数到远程连接页（点击左侧「保存」可加密留存）', 'ok');
    });
    $('btnWifiDefaultDerp').addEventListener('click', () => {
      $('wifiDerpHost').value = '';
      $('wifiDerpIp').value = '';
      $('wifiDerpPort').value = '443';
      $('wifiStunPort').value = '3478';
      $('wifiVerifyCert').checked = true;
      toast('已恢复官方默认 DERP 字段（需点写入 wifi.txt 保存）', 'info');
    });

    $('wifiLedBrightness').addEventListener('input', syncLedSwatchesUI);
    Object.keys(LED_SWATCH_EFFECTS).forEach((id) => {
      $(id).addEventListener('input', syncLedSwatchesUI);
      $(id).addEventListener('change', syncLedSwatchesUI);
    });
    document.querySelectorAll('[data-led-preset]').forEach((btn) => {
      btn.addEventListener('click', () => {
        applyLedPreset(btn.dataset.ledPreset);
        toast(`已应用状态灯配色：${btn.textContent}（点击「写入 led.txt」保存生效）`, 'info');
      });
    });

    // Diag tools
    $('btnRunDiag').addEventListener('click', () => runDiag(false));
    $('btnDetachAllLocal').addEventListener('click', () => {
      if (window.confirm('将卸载所有来自 127.0.0.1 的 USB/IP 设备，包括其他程序正在使用的设备。确认继续？')) detachPort('', true);
    });
    $('btnAddFwRule').addEventListener('click', async () => {
      try {
        await api('/api/tools/firewall', { method: 'POST' });
        toast('已弹出管理员 UAC 授权窗口，完成后请点「重新检测」', 'info');
        setTimeout(() => runDiag(true), 3000);
      } catch (e) { toast(e.message, 'err'); }
    });
    $('btnCopyFwCmd').addEventListener('click', async () => {
      const cmd = (state.diag && state.diag.firewallCommand) || '';
      if (!cmd) return;
      await navigator.clipboard.writeText(cmd);
      toast('已复制防火墙 PowerShell 命令', 'ok');
    });
    $('btnUpdateDriver').addEventListener('click', async () => {
      try {
        await api('/api/tools/update-driver', { method: 'POST' });
        toast('已弹出管理员驱动安装/更新窗口', 'info');
      } catch (e) { toast(e.message, 'err'); }
    });

    // Log dock
    $('btnToggleLog').addEventListener('click', () => $('logDock').classList.toggle('collapsed'));
    $('logLevelFilter').addEventListener('change', renderAllLogs);
    $('logSearch').addEventListener('input', renderAllLogs);
    $('btnClearLogs').addEventListener('click', async () => {
      try { await api('/api/logs/clear', { method: 'POST' }); } catch (e) { toast(e.message, 'err'); }
    });
    $('btnCopyLogs').addEventListener('click', async () => {
      const text = state.logs.filter(matchesLogFilter).map((e) => `${e.time} ${e.text}`).join('\n');
      await navigator.clipboard.writeText(text);
      toast('已复制脱敏日志', 'ok');
    });
  }

  async function init() {
    bindEvents();
    syncLedSwatchesUI();
    try {
      const data = await api('/api/bootstrap');
      state.presets = data.presets || [];
      state.profileState = data.profiles;
      state.logs = data.logs || [];
      renderProfiles(true);
      renderPresets();
      renderStatus(data.status);
      renderAllLogs();
      connectSSE();
      runDiag(true);
    } catch (e) {
      toast('初始化失败：' + e.message, 'err');
    }
    setInterval(updateUptime, 1000);
  }

  init();
})();
