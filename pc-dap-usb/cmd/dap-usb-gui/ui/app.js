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
    flash: {
      channel: 'auto',
      usbProbes: [],
      chips: [],
      selectedChipId: '',
      algos: [],
      catalog: [],
      algoDir: '',
      loadedImage: null,
      readImage: null,
      chip: null,
      protection: null,
      busy: false,
      chipResolveSeq: 0,
      resolving: 0,
      rebasePending: false,
      hexView: {
        source: 'loaded',
        mode: 'dump',
        segIndex: 0,
        offset: 0,
        limit: 4096,
        lastData: null,
        lastFindQuery: '',
      },
    },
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
    if (entry && entry.msg) {
      if (state.flash.resolving && entry.msg.startsWith('[Chip] ')) {
        $('chipAlgoStrategyHint').textContent = entry.msg.slice(7);
      } else if (state.flash.pullingAlgo && entry.msg.startsWith('[Algo] ')) {
        $('algoDirHint').textContent = entry.msg.slice(7);
      }
    }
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
        else if (msg.type === 'flash_progress' && msg.flash) renderFlashProgress(msg.flash);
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
    if (tab === 'flash') {
      refreshUsbProbes(true);
    }
  }

  // ==================== HEX FLASHING, PROTECTION & ALGO REPO ====================

  function fmtHexAddr(v) {
    if (typeof v !== 'number' || Number.isNaN(v)) return '0x00000000';
    return '0x' + (v >>> 0).toString(16).toUpperCase().padStart(8, '0');
  }

  function arrayBufferToBase64(buf) {
    const bytes = new Uint8Array(buf);
    const chunk = 0x8000;
    let binary = '';
    for (let i = 0; i < bytes.length; i += chunk) {
      binary += String.fromCharCode.apply(null, bytes.subarray(i, i + chunk));
    }
    return window.btoa(binary);
  }

  function setFlashBusy(busy, allowCancel = true) {
    state.flash.busy = busy;
    $('btnStartFlash').disabled = busy;
    $('btnProbeTarget').disabled = busy;
    $('btnReadProt').disabled = busy;
    $('btnApplyProtOnly').disabled = busy;
    $('btnQuickUnlockChip').disabled = busy;
    $('btnReadChipFlash').disabled = busy;
    $('btnResolveChipAlgo').disabled = busy;
    $('btnCancelFlash').disabled = !busy || !allowCancel;
    if (!busy && state.flash.rebasePending) {
      rebaseLoadedBinIfNeeded(true);
    }
  }

  function renderLoadedFirmwareCard(img, crc32, segCount, fromRead = false) {
    if (!img) return;
    const isBin = img.format === 'bin';
    $('binAddrField').classList.toggle('hidden', !isBin);
    if (isBin && typeof img.lowestAddress === 'number') {
      $('flashBinAddr').value = fmtHexAddr(img.lowestAddress);
    }
    $('hexDropZone').classList.add('loaded');
    $('hexFormatBadge').textContent = img.format === 'ihex' ? 'Intel HEX' : 'RAW BIN';
    const prefix = fromRead ? '已加载（来自芯片读出）：' : '已加载：';
    const segText = segCount ? ` · ${segCount} 段` : '';
    $('hexDropTitle').textContent = `${prefix}${img.fileName} (${(img.totalBytes / 1024).toFixed(2)} KB${segText})`;
    $('hexDropMeta').textContent = `地址范围 ${fmtHexAddr(img.lowestAddress)} – ${fmtHexAddr(img.highestAddress)}${crc32 ? ' · CRC32=' + crc32 : ''}${img.entryAddress != null ? ' · Entry=' + fmtHexAddr(img.entryAddress) : ''}`;
    $('flashMetricHex').textContent = `${(img.totalBytes / 1024).toFixed(1)} KB (${fromRead ? 'READ' : (img.format || 'HEX').toUpperCase()})`;
  }

  async function rebaseLoadedBinIfNeeded(silent = false) {
    if (!state.flash.loadedImage || state.flash.loadedImage.format !== 'bin') return;
    if (state.flash.busy) {
      state.flash.rebasePending = true;
      return;
    }
    state.flash.rebasePending = false;
    const addrStr = $('flashBinAddr').value.trim();
    if (!addrStr) return;
    try {
      const res = await api('/api/flash/rebase-bin', {
        method: 'POST',
        body: {
          binBaseAddr: addrStr,
          mode: state.flash.hexView.mode || 'dump',
        },
      });
      state.flash.loadedImage = res.image;
      renderLoadedFirmwareCard(res.image, res.crc32, res.segmentCount, false);
      if (state.flash.hexView.source === 'loaded' && res.hexView) {
        renderHexViewport(res.hexView);
      }
      if (!silent) {
        toast(`BIN 基址已更新为 ${fmtHexAddr(res.image.lowestAddress)}`, 'ok');
      }
    } catch (e) {
      toast(e.message, 'err');
    }
  }

  function renderChipSelector(filterText = '') {
    const sel = $('flashChipSelect');
    const prev = state.flash.selectedChipId || sel.value || '';
    const q = (filterText || '').trim().toLowerCase();
    const tokens = q ? q.split(/\s+/) : [];
    sel.innerHTML = '';

    const autoOpt = document.createElement('option');
    autoOpt.value = '';
    autoOpt.textContent = '自动探测（连接芯片时识别或手动选择型号）';
    sel.appendChild(autoOpt);

    const groups = new Map();
    (state.flash.chips || []).forEach((c) => {
      if (tokens.length) {
        const hay = `${c.id} ${c.name} ${c.vendor} ${c.series} ${c.core}`.toLowerCase();
        if (!tokens.every((t) => hay.includes(t))) return;
      }
      const key = `${c.series} · ${c.vendor}`;
      if (!groups.has(key)) groups.set(key, []);
      groups.get(key).push(c);
    });

    groups.forEach((items, groupLabel) => {
      const og = document.createElement('optgroup');
      og.label = groupLabel;
      items.forEach((c) => {
        const opt = document.createElement('option');
        opt.value = c.id;
        const directTag = c.hasBuiltinDirect ? ' [支持直驱]' : '';
        opt.textContent = `${c.name}${directTag}`;
        if (c.id === prev) opt.selected = true;
        og.appendChild(opt);
      });
      sel.appendChild(og);
    });

    if (prev && !Array.from(sel.options).some((o) => o.value === prev)) {
      const customOpt = document.createElement('option');
      customOpt.value = prev;
      customOpt.textContent = `自定义型号：${prev}`;
      customOpt.selected = true;
      sel.appendChild(customOpt);
    }
  }

  function applyChipDefaultsToForm(chip) {
    if (!chip) return;
    if (chip.flashBase !== undefined) {
      const hexBase = fmtHexAddr(chip.flashBase);
      $('readFlashAddr').value = hexBase;
      // Preserve a user-customized BIN offset when a .bin is already loaded, unless still at a default base.
      const curBin = $('flashBinAddr').value.trim().toUpperCase();
      const hasLoadedBin = !!(state.flash.loadedImage && state.flash.loadedImage.format === 'bin');
      if (!hasLoadedBin || curBin === '' || curBin === '0X08000000' || curBin === '0X00000000') {
        $('flashBinAddr').value = hexBase;
        if (hasLoadedBin && curBin !== hexBase.toUpperCase()) {
          rebaseLoadedBinIfNeeded(true);
        }
      }
    }
    if (chip.flashSizeKB > 0) {
      const bytes = chip.flashSizeKB * 1024;
      const lenSel = $('readFlashLen');
      const hasOpt = Array.from(lenSel.options).some((o) => parseInt(o.value, 10) === bytes);
      if (hasOpt) {
        lenSel.value = String(bytes);
      } else {
        lenSel.value = '0';
      }
    }
    if (chip.ramBase) {
      $('flashRamBase').placeholder = `自动 (${fmtHexAddr(chip.ramBase)})`;
    }
    if (chip.ramSize) {
      $('flashRamSize').placeholder = `自动 (${chip.ramSize} B)`;
    }
  }

  function endChipResolve() {
    state.flash.resolving = 0;
    const btn = $('btnResolveChipAlgo');
    btn.disabled = state.flash.busy;
    btn.textContent = '自动匹配 / 拉取算法';
  }

  async function selectChipAndResolveAlgo(chipIdOrCustom, allowOnlinePull = true, silentToast = false) {
    const seq = ++state.flash.chipResolveSeq;
    const id = (chipIdOrCustom || '').trim();
    state.flash.selectedChipId = id;
    // Drop the previous chip's algorithm right away, so it cannot be used for this one.
    $('flashAlgoSelect').value = 'auto';
    if (!id) {
      endChipResolve();
      setPill('chipAlgoStrategyPill', '自动探测', '');
      $('chipAlgoStrategyHint').textContent = '未固定型号，烧录时将自动识别连接的目标芯片并匹配算法。';
      return;
    }

    const foundPreset = (state.flash.chips || []).find((c) => c.id.toLowerCase() === id.toLowerCase());
    if (foundPreset) applyChipDefaultsToForm(foundPreset);

    state.flash.resolving = seq;
    const btn = $('btnResolveChipAlgo');
    btn.disabled = true;
    btn.textContent = '匹配 / 拉取中...';
    setPill('chipAlgoStrategyPill', '解析中...', 'warn');
    $('chipAlgoStrategyHint').textContent = `正在为 ${id} 检查本地算法库与内置直驱，若均无将自动从网络拉取 .FLM 到本地...`;

    try {
      const res = await api('/api/flash/select-chip', {
        method: 'POST',
        body: { chipId: id, allowOnlinePull },
      });
      if (res.algos) {
        state.flash.algos = res.algos;
        renderAlgoDropdowns();
      }
      // Drop stale response if user already switched to another chip while this request was in flight!
      if (seq !== state.flash.chipResolveSeq) return;
      const rsl = res.resolution;
      if (rsl) {
        applyChipDefaultsToForm(rsl.chip);
        if (rsl.algoId) {
          $('flashAlgoSelect').value = rsl.algoId;
        } else {
          $('flashAlgoSelect').value = 'auto';
        }
        if (rsl.strategy === 'local_flm') {
          setPill('chipAlgoStrategyPill', '本地 .FLM', 'ok');
        } else if (rsl.strategy === 'builtin_direct') {
          setPill('chipAlgoStrategyPill', '内置直驱', 'ok');
        } else if (rsl.strategy === 'pulled_flm') {
          setPill('chipAlgoStrategyPill', '已在线拉取', 'ok');
        } else {
          setPill('chipAlgoStrategyPill', '需手动导入', 'warn');
        }
        $('chipAlgoStrategyHint').textContent = rsl.message || '';
        if (!silentToast) toast(rsl.message, rsl.strategy === 'unavailable' ? 'warn' : 'ok');
      }
    } catch (e) {
      if (seq !== state.flash.chipResolveSeq) return;
      setPill('chipAlgoStrategyPill', '拉取失败', 'err');
      $('chipAlgoStrategyHint').textContent = e.message;
      if (!silentToast) toast(e.message, 'err');
    } finally {
      if (seq === state.flash.chipResolveSeq) endChipResolve();
    }
  }

  function updateHexToolbarButtons(viewData) {
    const hasData = !!(viewData && !viewData.empty);
    $('btnExportHex').disabled = !hasData;
    $('btnExportBin').disabled = !hasData;
    $('btnHexCopyPage').disabled = !hasData;
    $('btnUseReadAsLoaded').disabled = !(viewData && viewData.hasRead);

    const page = (viewData && viewData.page) || 0;
    const totalPages = (viewData && viewData.totalPages) || 0;
    $('btnHexPrev').disabled = !hasData || page <= 1;
    $('btnHexNext').disabled = !hasData || page >= totalPages;
    $('hexViewPageInfo').textContent = hasData ? `第 ${page} / ${totalPages} 页` : '0 / 0 页';

    // Update source button badges
    document.querySelectorAll('#hexViewSourceSeg .seg-btn').forEach((b) => {
      b.classList.toggle('active', b.dataset.src === state.flash.hexView.source);
    });
    document.querySelectorAll('#hexViewModeSeg .seg-btn').forEach((b) => {
      b.classList.toggle('active', b.dataset.mode === state.flash.hexView.mode);
    });
  }

  function renderHexViewport(viewData) {
    state.flash.hexView.lastData = viewData;
    if (viewData && viewData.mode) {
      state.flash.hexView.mode = viewData.mode === 'ihex' ? 'ihex' : 'dump';
    }
    updateHexToolbarButtons(viewData);
    const vp = $('hexViewport');
    const diffBadge = $('hexDiffBadge');
    diffBadge.classList.add('hidden');

    if (!viewData || viewData.empty) {
      const hint = state.flash.hexView.source === 'read'
        ? '尚未读取目标芯片 Flash。点击上方「读取芯片 Flash」即可通过 USB 或远程读出并展示 HEX 数据。'
        : '尚未加载本地 HEX/BIN 固件。点击左侧选择或拖拽 .hex 文件即可实时预览。';
      vp.innerHTML = `<div class="hex-empty">${hint}</div>`;
      $('hexViewMetaBadge').textContent = hint;
      $('hexViewSegSelect').innerHTML = '<option value="0">无数据段</option>';
      return;
    }

    state.flash.hexView.segIndex = viewData.segIndex || 0;
    state.flash.hexView.offset = viewData.offset || 0;

    const srcLabel = viewData.source === 'read' ? '芯片读出' : '本地加载';
    $('hexViewMetaBadge').textContent =
      `[${srcLabel}] ${viewData.fileName} · ${(viewData.totalBytes / 1024).toFixed(2)} KB (${viewData.totalBytes} B) · 范围 ${fmtHexAddr(viewData.lowestAddress)}–${fmtHexAddr(viewData.highestAddress)} · CRC32=${viewData.crc32}`;

    const segSel = $('hexViewSegSelect');
    segSel.innerHTML = '';
    (viewData.segments || []).forEach((s) => {
      const opt = document.createElement('option');
      opt.value = String(s.index);
      opt.textContent = `段 ${s.index}: ${fmtHexAddr(s.address)} (${s.size >= 1024 ? (s.size / 1024).toFixed(1) + ' KB' : s.size + ' B'})`;
      if (s.index === viewData.segIndex) opt.selected = true;
      segSel.appendChild(opt);
    });

    if (viewData.mode === 'ihex') {
      const frag = document.createDocumentFragment();
      const lines = viewData.ihexLines || [];
      lines.forEach((line) => {
        const div = document.createElement('div');
        div.className = 'ihex-line';
        if (line.startsWith(':') && line.length >= 11) {
          const sColon = document.createElement('span'); sColon.className = 'ih-colon'; sColon.textContent = ':';
          const sLen = document.createElement('span'); sLen.className = 'ih-len'; sLen.textContent = line.slice(1, 3);
          const sAddr = document.createElement('span'); sAddr.className = 'ih-addr'; sAddr.textContent = line.slice(3, 7);
          const sType = document.createElement('span'); sType.className = 'ih-type'; sType.textContent = line.slice(7, 9);
          const sData = document.createElement('span'); sData.className = 'ih-data'; sData.textContent = line.slice(9, line.length - 2);
          const sChk = document.createElement('span'); sChk.className = 'ih-chk'; sChk.textContent = line.slice(line.length - 2);
          div.append(sColon, sLen, sAddr, sType, sData, sChk);
        } else {
          div.textContent = line;
        }
        frag.appendChild(div);
      });
      vp.innerHTML = '';
      vp.appendChild(frag);
      vp.scrollTop = 0;
      return;
    }

    if (viewData.pageDiffBytes > 0) {
      diffBadge.textContent = `本页与另一缓冲差异 ${viewData.pageDiffBytes} B`;
      diffBadge.classList.remove('hidden');
    }

    const frag = document.createDocumentFragment();
    const hdr = document.createElement('div');
    hdr.className = 'hex-header-row';
    hdr.textContent = 'Address     00 01 02 03   04 05 06 07   08 09 0A 0B   0C 0D 0E 0F   | ASCII';
    frag.appendChild(hdr);

    let scrollTargetRow = null;
    (viewData.rows || []).forEach((r) => {
      const row = document.createElement('div');
      row.className = `hex-row${r.allFF ? ' all-ff' : ''}`;

      const addrSpan = document.createElement('span');
      addrSpan.className = 'hex-addr';
      addrSpan.textContent = `${fmtHexAddr(r.address)}:`;
      row.appendChild(addrSpan);

      const bytesWrap = document.createElement('span');
      bytesWrap.className = 'hex-bytes';
      const hexStr = r.bytesHex || '';
      const count = Math.floor(hexStr.length / 2);
      const diffMask = r.diffMask || 0;
      for (let i = 0; i < 16; i++) {
        const bEl = document.createElement('span');
        let cls = 'hex-byte';
        if (i === 3 || i === 7 || i === 11) cls += ' gap';
        if (i < count) {
          const byteHex = hexStr.slice(i * 2, i * 2 + 2);
          bEl.textContent = byteHex;
          if (byteHex === 'FF') cls += ' ff';
          if ((diffMask & (1 << i)) !== 0) cls += ' diff';
          if (r.highlightAt === i) {
            cls += ' hl';
            scrollTargetRow = row;
          }
        } else {
          bEl.textContent = '  ';
        }
        bEl.className = cls;
        bytesWrap.appendChild(bEl);
      }
      row.appendChild(bytesWrap);

      const asciiSpan = document.createElement('span');
      asciiSpan.className = 'hex-ascii';
      asciiSpan.textContent = r.ascii || '';
      row.appendChild(asciiSpan);

      frag.appendChild(row);
    });

    vp.innerHTML = '';
    vp.appendChild(frag);
    if (scrollTargetRow) {
      scrollTargetRow.scrollIntoView({ block: 'center' });
    } else {
      vp.scrollTop = 0;
    }
  }

  async function fetchHexView(extraParams = {}) {
    const hv = state.flash.hexView;
    const params = new URLSearchParams({
      source: hv.source,
      mode: hv.mode,
      seg: String(hv.segIndex),
      offset: String(hv.offset),
      limit: String(hv.limit),
    });
    Object.entries(extraParams).forEach(([k, v]) => {
      if (v !== undefined && v !== null && v !== '') params.set(k, String(v));
    });
    try {
      const res = await api(`/api/flash/hex-view?${params.toString()}`);
      renderHexViewport(res);
      if (res.notice) toast(res.notice, 'info');
    } catch (e) {
      toast(e.message, 'err');
    }
  }

  async function readChipFlash() {
    setFlashBusy(true);
    renderFlashProgress({ stage: 'connect', percent: 2, message: '准备读取目标芯片 Flash...' });
    try {
      const payload = Object.assign(buildFlashChannelPayload(), {
        chipId: state.flash.selectedChipId || $('flashChipSelect').value || '',
        startAddr: $('readFlashAddr').value.trim() || '0x08000000',
        lengthBytes: parseInt($('readFlashLen').value, 10) || 0,
        mode: state.flash.hexView.mode || 'dump',
      });
      const res = await api('/api/flash/read-chip', { method: 'POST', body: payload });
      state.flash.readImage = res.image;
      if (res.chip) renderChipAndProtection(res.chip, state.flash.protection);
      state.flash.hexView.source = 'read';
      state.flash.hexView.segIndex = 0;
      state.flash.hexView.offset = 0;
      if (res.hexView) {
        renderHexViewport(res.hexView);
      } else {
        await fetchHexView();
      }
      toast(`已读取芯片 Flash ${(res.image.totalBytes / 1024).toFixed(1)} KB (CRC32=${res.crc32})`, 'ok');
    } catch (e) {
      renderFlashProgress({ stage: 'error', percent: 0, message: '读取失败：' + e.message });
      toast(e.message, 'err');
    } finally {
      setFlashBusy(false);
    }
  }

  async function exportHexBuffer(format) {
    const src = state.flash.hexView.source || 'loaded';
    try {
      const resp = await fetch(`/api/flash/export?source=${encodeURIComponent(src)}&format=${encodeURIComponent(format)}`, {
        headers: { 'X-Session-Token': SESSION_TOKEN },
      });
      if (!resp.ok) {
        const d = await resp.json().catch(() => ({ error: `HTTP ${resp.status}` }));
        throw new Error(d.error || `导出失败 (${resp.status})`);
      }
      const blob = await resp.blob();
      let filename = `firmware.${format}`;
      const cd = resp.headers.get('Content-Disposition') || '';
      const mStar = cd.match(/filename\*\s*=\s*UTF-8''([^;\r\n]+)/i);
      const mPlain = cd.match(/filename="([^"]+)"/i);
      if (mStar && mStar[1]) {
        try {
          filename = decodeURIComponent(mStar[1].trim());
        } catch (_) {
          filename = mStar[1].trim();
        }
      } else if (mPlain && mPlain[1]) {
        filename = mPlain[1];
      }
      const url = URL.createObjectURL(blob);
      const a = document.createElement('a');
      a.href = url;
      a.download = filename;
      document.body.appendChild(a);
      a.click();
      a.remove();
      setTimeout(() => URL.revokeObjectURL(url), 1000);
      toast(`已导出 ${filename}`, 'ok');
    } catch (e) {
      toast(e.message, 'err');
    }
  }

  function renderFlashProgress(ev) {
    const fill = $('flashProgressFill');
    const pct = Math.max(0, Math.min(100, ev.percent || 0));
    fill.classList.toggle('error', ev.stage === 'error');
    fill.style.width = `${ev.stage === 'error' ? 100 : pct}%`;
    $('flashProgressPct').textContent = `${pct}%`;
    $('flashProgressStage').textContent = ev.message || ev.stage || '';
  }

  function buildFlashChannelPayload() {
    return {
      channel: state.flash.channel || 'auto',
      usbSelector: $('flashUsbSelect').value || 'auto',
      swdClockHz: parseInt($('flashSwdClock').value, 10) || 2000000,
      profileId: state.profileState.activeId || 'default',
      remoteConfig: readFormConfig(),
    };
  }

  function setFlashChannel(ch) {
    state.flash.channel = ['auto', 'usb', 'remote'].includes(ch) ? ch : 'auto';
    document.querySelectorAll('#flashChannelSegment .seg-btn').forEach((b) => {
      b.classList.toggle('active', b.dataset.ch === state.flash.channel);
    });
    $('flashUsbProbeField').classList.toggle('hidden', state.flash.channel === 'remote');
  }

  function renderUsbProbes(probes) {
    state.flash.usbProbes = probes || [];
    const sel = $('flashUsbSelect');
    const prev = sel.value;
    sel.innerHTML = '';

    const autoOpt = document.createElement('option');
    autoOpt.value = 'auto';
    autoOpt.textContent = state.flash.usbProbes.length
      ? `自动选择 (${state.flash.usbProbes[0].label})`
      : '未检测到本地 USB 探针（可切远程网络直连或启动虚拟 USB）';
    sel.appendChild(autoOpt);

    state.flash.usbProbes.forEach((p) => {
      const opt = document.createElement('option');
      opt.value = p.id;
      opt.textContent = `${p.label} · ${p.packetSize}B×${p.packetCount}`;
      if (p.id === prev) opt.selected = true;
      sel.appendChild(opt);
    });
  }

  async function refreshUsbProbes(silent = false) {
    try {
      const res = await api('/api/flash/usb-probes');
      renderUsbProbes(res.probes || []);
      if (!silent) toast(`已刷新，检测到 ${(res.probes || []).length} 个本地 USB 探针`, 'ok');
    } catch (e) {
      if (!silent) toast(e.message, 'err');
    }
  }

  function renderChipAndProtection(chip, prot) {
    if (chip) {
      state.flash.chip = chip;
      $('flashMetricChip').textContent = chip.name || 'Unknown MCU';
      $('flashMetricChipSub').textContent = `${chip.coreName || 'ARM'} · DPIDR=${fmtHexAddr(chip.dpidr)}${chip.flashSizeKB ? ' · ' + chip.flashSizeKB + 'KB' : ''}`;
      if (!$('flashRamBase').value && chip.ramBase) {
        $('flashRamBase').placeholder = `自动 (${fmtHexAddr(chip.ramBase)})`;
      }
      if (!$('flashRamSize').value && chip.ramSize) {
        $('flashRamSize').placeholder = `自动 (${chip.ramSize} B)`;
      }
    }
    if (prot) {
      state.flash.protection = prot;
      if (!prot.supported) {
        const readFailed = (prot.rdpText || '').startsWith('读取失败');
        setPill('flashMetricRdpPill', readFailed ? '读取失败' : '需OPT算法', readFailed ? 'err' : 'warn');
        setPill('flashMetricWrpPill', readFailed ? '读取失败' : '需OPT算法', readFailed ? 'err' : 'warn');
        $('flashMetricRdp').textContent = readFailed ? '未知（读取失败）' : '未知（需专用 OPT 算法）';
        $('flashMetricWrp').textContent = readFailed ? '未知（读取失败）' : '未知（需专用 OPT 算法）';
      } else {
        setPill('flashMetricRdpPill', prot.rdpActive ? `Level ${prot.rdpLevel} 已保护` : 'Level 0 未保护', prot.rdpActive ? 'warn' : 'ok');
        setPill('flashMetricWrpPill', prot.wrpActive ? '已开启写保护' : '未保护', prot.wrpActive ? 'warn' : 'ok');
        $('flashMetricRdp').textContent = prot.rdpActive ? `已锁定 (Level ${prot.rdpLevel})` : '未保护 (Level 0)';
        $('flashMetricWrp').textContent = prot.wrpActive ? '存在扇区写保护' : '全部扇区可写';
      }

      const regPairs = prot.registers ? Object.entries(prot.registers).map(([k, v]) => `${k}=${v}`).join('  ') : '';
      $('flashMetricRdpReg').textContent = regPairs || prot.controller || '—';
      $('flashMetricWrpSub').textContent = prot.wrpText || '—';

      let banner = `【${prot.controller || '目标选项字节'}】\n读保护：${prot.rdpText}\n写保护：${prot.wrpText}`;
      if (prot.mismatch) banner += `\n警告：读回结果与请求不一致：${prot.mismatch}`;
      if (prot.notice) banner += `\n提示：${prot.notice}`;
      $('protLiveBanner').textContent = banner;
      $('protLiveBanner').style.whiteSpace = 'pre-line';
    }
  }

  // Returns why a protection write cannot be reported as successful, or '' when it can.
  function protectionWriteWarning(prot) {
    if (!prot) return '';
    if (!prot.supported && (prot.rdpText || '').startsWith('读取失败')) {
      return '选项字节已写入，但无法读回确认。请给目标板断电重新上电后读取保护状态。';
    }
    return prot.mismatch ? `读回结果与请求不一致：${prot.mismatch}` : '';
  }

  function renderAlgoDropdowns() {
    const algos = state.flash.algos || [];
    const flashAlgos = algos.filter((a) => !a.isOptionByte);
    const optAlgos = algos.filter((a) => a.isOptionByte);

    $('algoCachedCount').textContent = String(algos.length);
    $('flashMetricAlgoSub').textContent = `本地已缓存 ${algos.length} 个 .FLM 算法`;
    if (state.flash.algoDir) {
      $('algoDirHint').textContent = `本地算法缓存目录：${state.flash.algoDir}`;
    }

    const sel = $('flashAlgoSelect');
    const prev = sel.value;
    sel.innerHTML = '';
    const autoOpt = document.createElement('option');
    autoOpt.value = 'auto';
    autoOpt.textContent = '自动匹配已缓存 .FLM（未匹配时对 STM32F0/F1/G0 使用内置直写驱动）';
    sel.appendChild(autoOpt);

    flashAlgos.forEach((a) => {
      const opt = document.createElement('option');
      opt.value = a.id;
      const kb = Math.max(1, Math.round((a.flashSize || 0) / 1024));
      opt.textContent = `${a.fileName} — ${a.deviceName} [${fmtHexAddr(a.flashBase)}, ${kb} KB]`;
      if (a.id === prev) opt.selected = true;
      sel.appendChild(opt);
    });

    const builtinOpt = document.createElement('option');
    builtinOpt.value = 'builtin';
    builtinOpt.textContent = '强制使用内置寄存器直写驱动（仅 STM32F0/F1/GD32F1/STM32G0）';
    if (prev === 'builtin') builtinOpt.selected = true;
    sel.appendChild(builtinOpt);

    const optSel = $('protOptAlgoSelect');
    const prevOpt = optSel.value;
    optSel.innerHTML = '';
    const noneOpt = document.createElement('option');
    noneOpt.value = '';
    noneOpt.textContent = optAlgos.length ? '不使用（默认采用内置寄存器级选项字节驱动）' : '暂无已缓存的 *_OPT.FLM 选项字节算法';
    optSel.appendChild(noneOpt);
    optAlgos.forEach((a) => {
      const o = document.createElement('option');
      o.value = a.id;
      o.textContent = `${a.fileName} — ${a.deviceName} (${fmtHexAddr(a.flashBase)})`;
      if (a.id === prevOpt) o.selected = true;
      optSel.appendChild(o);
    });

    renderCachedAlgoList();
  }

  function renderCachedAlgoList() {
    const box = $('algoCachedList');
    const algos = state.flash.algos || [];
    box.innerHTML = '';
    if (!algos.length) {
      box.textContent = '本地尚无缓存的 .FLM 算法。可在左侧检索芯片系列点击「拉取到本地」，或点上方「扫描本机 Keil / Pack」。';
      return;
    }
    algos.forEach((a) => {
      const row = document.createElement('div');
      row.className = 'algo-row';

      const meta = document.createElement('div');
      meta.className = 'algo-meta';
      const title = document.createElement('div');
      title.className = 'algo-title';
      const nameSpan = document.createElement('span');
      nameSpan.className = 'mono';
      nameSpan.textContent = a.fileName;
      const badge = document.createElement('span');
      badge.className = `pill ${a.isOptionByte ? 'warn' : 'ok'}`;
      badge.textContent = a.isOptionByte ? '选项字节 OPT' : '主存 Flash';
      title.appendChild(nameSpan);
      title.appendChild(badge);

      const desc = document.createElement('div');
      desc.className = 'algo-desc mono';
      const sizeText = a.flashSize >= 1024 ? `${Math.round(a.flashSize / 1024)}KB` : `${a.flashSize}B`;
      desc.textContent = `${a.deviceName} · 基址 ${fmtHexAddr(a.flashBase)} (${sizeText}) · 页 ${a.pageSize}B`;
      meta.appendChild(title);
      meta.appendChild(desc);

      const acts = document.createElement('div');
      acts.className = 'algo-actions';

      const btnUse = document.createElement('button');
      btnUse.type = 'button';
      btnUse.className = 'btn ghost xs';
      btnUse.textContent = '选用';
      btnUse.addEventListener('click', () => {
        if (a.isOptionByte) {
          $('protOptAlgoSelect').value = a.id;
          toast(`已选用选项字节算法：${a.fileName}`, 'ok');
        } else {
          $('flashAlgoSelect').value = a.id;
          toast(`已选用烧录算法：${a.fileName}`, 'ok');
        }
      });
      acts.appendChild(btnUse);

      const btnSyncU = document.createElement('button');
      btnSyncU.type = 'button';
      btnSyncU.className = 'btn ghost xs';
      btnSyncU.title = '拷贝该 .FLM 到已插入的探针 U 盘 /algo/ 目录供离线拖拽烧录';
      btnSyncU.textContent = '拷入U盘';
      btnSyncU.addEventListener('click', async () => {
        let drive = $('probeDriveSelect').value;
        if (!drive) {
          const dr = await api('/api/probe/drives').catch(() => ({ drives: [] }));
          populateDrives(dr.drives || []);
          drive = $('probeDriveSelect').value;
        }
        if (!drive) { toast('请先插入探针物理 USB U 盘', 'warn'); return; }
        try {
          const r = await api('/api/algos/sync-to-drive', { method: 'POST', body: { id: a.id, drive } });
          toast(`已同步到 ${r.path}`, 'ok');
        } catch (e) { toast(e.message, 'err'); }
      });
      acts.appendChild(btnSyncU);

      const btnDel = document.createElement('button');
      btnDel.type = 'button';
      btnDel.className = 'btn ghost xs danger-text';
      btnDel.textContent = '删除';
      btnDel.addEventListener('click', async () => {
        try {
          const r = await api('/api/algos/delete', { method: 'POST', body: { id: a.id } });
          state.flash.algos = r.algos || [];
          renderAlgoDropdowns();
          toast(`已移除算法 ${a.fileName}`, 'ok');
        } catch (e) { toast(e.message, 'err'); }
      });
      acts.appendChild(btnDel);

      row.appendChild(meta);
      row.appendChild(acts);
      box.appendChild(row);
    });
  }

  function renderPackCatalog(catalog) {
    state.flash.catalog = catalog || [];
    const box = $('algoCatalogList');
    box.innerHTML = '';
    if (!state.flash.catalog.length) {
      box.textContent = '未找到匹配的芯片支持包。可点击右上角「同步 Keil 官方全量索引 (1000+)」或直接粘贴 .pack/.FLM 下载链接后点「检索 / 直接拉取」。';
      return;
    }
    state.flash.catalog.forEach((p) => {
      const row = document.createElement('div');
      row.className = 'algo-row';

      const meta = document.createElement('div');
      meta.className = 'algo-meta';
      const title = document.createElement('div');
      title.className = 'algo-title';
      const sName = document.createElement('span');
      sName.textContent = `${p.series || p.name} (${p.vendor})`;
      const ver = document.createElement('span');
      ver.className = 'tag-mono';
      ver.textContent = p.version ? `v${p.version}` : p.id;
      title.appendChild(sName);
      title.appendChild(ver);

      const desc = document.createElement('div');
      desc.className = 'algo-desc';
      desc.textContent = p.description || p.packUrl;
      meta.appendChild(title);
      meta.appendChild(desc);

      const acts = document.createElement('div');
      acts.className = 'algo-actions';
      const btnPull = document.createElement('button');
      btnPull.type = 'button';
      btnPull.className = 'btn primary xs';
      btnPull.textContent = '拉取到本地';
      btnPull.addEventListener('click', async () => {
        btnPull.disabled = true;
        const origText = btnPull.textContent;
        btnPull.textContent = '拉取中...';
        state.flash.pullingAlgo = true;
        $('algoDirHint').textContent = `正在从 ${p.id} 拉取片内 .FLM 烧录算法...`;
        try {
          const filter = $('algoFilterInput').value.trim();
          const res = await api('/api/algos/pull', {
            method: 'POST',
            body: { packIdOrUrl: p.packUrl || p.id, filter },
          });
          state.flash.algos = res.algos || [];
          renderAlgoDropdowns();
          if (state.flash.selectedChipId) {
            // Re-match locally for the currently selected chip without overriding with an unrelated algo.
            await selectChipAndResolveAlgo(state.flash.selectedChipId, false, true);
          } else if (res.pulled && res.pulled.length && $('flashAlgoSelect').value === 'auto') {
            const firstMain = res.pulled.find((x) => !x.isOptionByte);
            if (firstMain) $('flashAlgoSelect').value = firstMain.id;
          }
          toast(`已拉取 ${(res.pulled || []).length} 个 ${p.series || p.name} 烧录算法到本地！`, 'ok');
        } catch (e) {
          toast(e.message, 'err');
        } finally {
          state.flash.pullingAlgo = false;
          if (state.flash.algoDir) $('algoDirHint').textContent = `本地算法缓存目录：${state.flash.algoDir}`;
          btnPull.disabled = false;
          btnPull.textContent = origText;
        }
      });
      acts.appendChild(btnPull);

      row.appendChild(meta);
      row.appendChild(acts);
      box.appendChild(row);
    });
  }

  async function handleHexFileSelected(file) {
    if (!file) return;
    if (state.flash.busy) {
      toast('当前正在执行烧录任务，请等待完成或取消后再更换固件文件', 'warn');
      return;
    }
    const isBin = file.name.toLowerCase().endsWith('.bin');
    $('binAddrField').classList.toggle('hidden', !isBin);
    try {
      const buf = await file.arrayBuffer();
      const b64 = arrayBufferToBase64(buf);
      const res = await api('/api/flash/parse-hex', {
        method: 'POST',
        body: {
          fileName: file.name,
          dataBase64: b64,
          binBaseAddr: $('flashBinAddr').value.trim() || '0x08000000',
          mode: state.flash.hexView.mode || 'dump',
        },
      });
      const img = res.image;
      state.flash.loadedImage = img;
      renderLoadedFirmwareCard(img, res.crc32, res.segmentCount, false);
      state.flash.hexView.source = 'loaded';
      state.flash.hexView.segIndex = 0;
      state.flash.hexView.offset = 0;
      if (res.hexView) {
        renderHexViewport(res.hexView);
      } else {
        fetchHexView();
      }
      toast(`固件解析成功：${img.totalBytes} 字节 (${res.segmentCount} 段)`, 'ok');
    } catch (e) {
      if (!state.flash.loadedImage) {
        $('hexDropZone').classList.remove('loaded');
      }
      toast(e.message, 'err');
    }
  }

  async function probeTargetMCU() {
    setFlashBusy(true);
    state.flash.protection = null;
    try {
      const res = await api('/api/flash/probe-target', {
        method: 'POST',
        body: buildFlashChannelPayload(),
      });
      renderChipAndProtection(res.chip, res.protection);
      // The probe result supersedes any chip selection still being resolved.
      state.flash.chipResolveSeq++;
      endChipResolve();
      if (res.matchedChip) {
        state.flash.selectedChipId = res.matchedChip.id;
        renderChipSelector($('flashChipFilter').value);
        $('flashChipSelect').value = res.matchedChip.id;
        applyChipDefaultsToForm(res.matchedChip);
      } else {
        // Different or unlisted chip connected: clear stale chip selection & stale algorithm!
        state.flash.selectedChipId = '';
        renderChipSelector($('flashChipFilter').value);
        $('flashChipSelect').value = '';
        $('flashAlgoSelect').value = 'auto';
        setPill('chipAlgoStrategyPill', '自动探测', '');
        $('chipAlgoStrategyHint').textContent = '已探测到新芯片，请在下拉框确认型号或选择对应 .FLM 算法。';
      }
      if (res.resolution) {
        if (res.resolution.strategy === 'unavailable' && res.matchedChip) {
          // Keep busy lock active while auto-pulling so concurrent flash cannot start mid-pull!
          await selectChipAndResolveAlgo(res.matchedChip.id, true, false);
          return;
        }
        $('flashAlgoSelect').value = res.resolution.algoId || 'auto';
        setPill('chipAlgoStrategyPill', res.resolution.strategy === 'local_flm' ? '本地 .FLM' : '内置直驱', 'ok');
        $('chipAlgoStrategyHint').textContent = res.resolution.message || '';
        toast(`已识别 ${res.chip.name}：${res.resolution.message}`, 'ok');
      } else if (res.recommendedAlgo) {
        $('flashAlgoSelect').value = res.recommendedAlgo.id;
        setPill('chipAlgoStrategyPill', '本地 .FLM', 'ok');
        $('chipAlgoStrategyHint').textContent = `已自动匹配本地算法：${res.recommendedAlgo.fileName}`;
        toast(`已识别 ${res.chip.name}，自动匹配算法 ${res.recommendedAlgo.fileName}`, 'ok');
      } else {
        $('flashAlgoSelect').value = 'auto';
        toast(`已识别目标芯片：${res.chip.name}`, 'ok');
      }
    } catch (e) {
      toast(e.message, 'err');
    } finally {
      setFlashBusy(false);
    }
  }

  async function applyProtectionAction(overrideRdp, overrideWrp) {
    const isQuickUnlock = Boolean(overrideRdp || overrideWrp);
    const rdp = overrideRdp || $('protRdpSelect').value;
    const wrp = overrideWrp || $('protWrpSelect').value;
    // Quick unlock MUST ignore any stale custom Option-Byte FLM / hex inputs!
    const optAlgo = isQuickUnlock ? '' : $('protOptAlgoSelect').value;
    const optHex = isQuickUnlock ? '' : $('protOptHexInput').value.trim();

    if (!isQuickUnlock) {
      if (optHex && !optAlgo) {
        toast('已填写自定义选项字节十六进制数据，但尚未选择对应的 *_OPT.FLM 算法（请先选择算法或清空自定义十六进制输入框）', 'err');
        return;
      }
      if (optAlgo && !optHex) {
        toast('已选择自定义选项字节算法，但尚未填写十六进制选项字节数据', 'err');
        return;
      }
      if (optAlgo && optHex) {
        const cleanHex = optHex.replace(/0x|[\s,\r\n]/gi, '');
        if (!cleanHex || cleanHex.length % 2 !== 0 || !/^[0-9a-f]+$/i.test(cleanHex)) {
          toast('自定义选项字节十六进制格式无效（示例: A5 5A FF 00）', 'err');
          return;
        }
        const b0 = parseInt(cleanHex.slice(0, 2), 16);
        const b1 = cleanHex.length >= 4 ? parseInt(cleanHex.slice(2, 4), 16) : -1;
        if (b0 === 0xCC || b1 === 0xCC) {
          toast('安全拦截：检测到选项字节在 RDP 位置包含 0xCC（Level 2 永久锁死值），已禁止写入！', 'err');
          return;
        }
        if (!window.confirm(`即将通过自定义 *_OPT.FLM 直接向芯片写入原始选项字节（${optHex}）。\n错误的选项字节可能导致芯片无法启动或锁定，请核对数据手册后确认继续！`)) {
          return;
        }
      }
    }

    if (!optHex && rdp === 'keep' && wrp === 'keep') {
      toast('请先选择需要修改的读保护或写保护选项', 'warn');
      return;
    }
    if (!optHex && rdp === 'level0') {
      // Always confirm: a cached "unlocked" state may belong to a board that has since been swapped.
      const prot = state.flash.protection;
      const msg = (prot && prot.supported && prot.rdpActive)
        ? '当前芯片处于读保护状态，解除读保护 (回退 Level 0) 会触发芯片硬件全片擦除！确认继续吗？'
        : '即将执行解除读保护 (Level 0) 操作。若目标芯片当前处于 RDP Level 1 锁定状态（或刚刚更换过板子/尚未读取状态），芯片硬件将自动整片擦除 Flash！确认继续吗？';
      if (!window.confirm(msg)) {
        return;
      }
    }
    if (!optHex && rdp === 'level1') {
      if (!window.confirm('开启读保护 (Level 1) 后，外部调试器将无法读取芯片 Flash（后续解锁时芯片会自动清空 Flash）。确认开启读保护吗？')) {
        return;
      }
    }

    // Disable Cancel button during Option-Byte erase/program so target is never left half-erased!
    setFlashBusy(true, false);
    try {
      const payload = Object.assign(buildFlashChannelPayload(), {
        chipId: state.flash.selectedChipId || $('flashChipSelect').value || '',
        rdp,
        wrp,
        startSector: parseInt($('protStartSector').value, 10) || 0,
        endSector: parseInt($('protEndSector').value, 10) || 0,
        protectMask: $('protMaskInput').value.trim(),
        optionAlgo: optAlgo,
        optionHex: optHex,
      });
      const res = await api('/api/flash/protection/apply', { method: 'POST', body: payload });
      renderChipAndProtection(res.chip, res.protection);
      const warning = protectionWriteWarning(res.protection);
      if (warning) toast(warning, 'warn');
      else toast('目标芯片读 / 写保护选项字节更新成功！', 'ok');
    } catch (e) {
      toast(e.message, 'err');
    } finally {
      setFlashBusy(false);
    }
  }

  async function startHexFlash() {
    if (!state.flash.loadedImage) {
      toast('请先点击或拖拽选择需要烧录的 .hex（或 .bin）固件文件', 'warn');
      return;
    }
    if (state.flash.resolving) {
      toast('正在为所选型号匹配烧录算法，请等匹配完成后再开始烧录', 'warn');
      return;
    }
    const applyProt = $('flashApplyProtAfter').checked;
    const rdp = $('protRdpSelect').value;
    const wrp = $('protWrpSelect').value;
    if (applyProt && rdp === 'level1') {
      if (!window.confirm('您勾选了烧录完成后开启读保护 (Level 1)，烧录校验后固件将被上锁保护。确认开始吗？')) {
        return;
      }
    }

    setFlashBusy(true, true);
    renderFlashProgress({ stage: 'connect', percent: 1, message: '正在准备烧录任务...' });
    try {
      const payload = Object.assign(buildFlashChannelPayload(), {
        chipId: state.flash.selectedChipId || $('flashChipSelect').value || '',
        algoId: $('flashAlgoSelect').value || 'auto',
        binBaseAddr: $('flashBinAddr').value.trim(),
        ramBase: $('flashRamBase').value.trim(),
        ramSize: parseInt($('flashRamSize').value, 10) || 0,
        eraseMode: $('flashEraseMode').value || 'sector',
        verify: $('flashVerify').checked,
        resetAfter: $('flashResetAfter').checked,
        autoUnlockBefore: $('flashAutoUnlock').checked,
        applyProtection: applyProt,
        rdp,
        wrp,
        startSector: parseInt($('protStartSector').value, 10) || 0,
        endSector: parseInt($('protEndSector').value, 10) || 0,
        protectMask: $('protMaskInput').value.trim(),
      });
      const res = await api('/api/flash/start', { method: 'POST', body: payload });
      const r = res.result;
      if (r && r.chip) {
        renderChipAndProtection(r.chip, r.postProtection || state.flash.protection);
      }
      toast(`烧录完成！写入 ${r.bytesWritten} 字节 (${r.pagesWritten} 页)，耗时 ${(r.elapsedMs / 1000).toFixed(2)}s`, 'ok');
      const warning = protectionWriteWarning(r.postProtection);
      if (warning) toast(warning, 'warn');
    } catch (e) {
      renderFlashProgress({ stage: 'error', percent: 0, message: '失败：' + e.message });
      toast(e.message, 'err');
    } finally {
      setFlashBusy(false);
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

    window.addEventListener('pagehide', (e) => {
      if (e.persisted) return;
      fetch('/api/window-closed', {
        method: 'POST',
        headers: { 'X-Session-Token': SESSION_TOKEN },
        keepalive: true,
      }).catch(() => {});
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

    // HEX Flash, Protection & Algorithm Repository events
    document.querySelectorAll('#flashChannelSegment .seg-btn').forEach((b) => {
      b.addEventListener('click', () => setFlashChannel(b.dataset.ch));
    });
    $('btnRefreshUsbProbes').addEventListener('click', () => refreshUsbProbes(false));
    $('btnProbeTarget').addEventListener('click', probeTargetMCU);
    $('btnReadProt').addEventListener('click', probeTargetMCU);
    $('btnQuickUnlockChip').addEventListener('click', () => applyProtectionAction('level0', 'none'));
    $('btnApplyProtOnly').addEventListener('click', () => applyProtectionAction(null, null));

    $('protWrpSelect').addEventListener('change', () => {
      const v = $('protWrpSelect').value;
      $('protRangeFields').classList.toggle('hidden', v !== 'range');
      $('protMaskField').classList.toggle('hidden', v !== 'mask');
    });

    $('hexDropZone').addEventListener('click', () => {
      if (state.flash.busy) {
        toast('当前正在执行烧录任务，请等待完成或取消后再更换固件文件', 'warn');
        return;
      }
      $('hexFileInput').value = '';
      $('hexFileInput').click();
    });
    $('hexFileInput').addEventListener('change', (ev) => {
      const file = ev.target.files && ev.target.files[0];
      ev.target.value = '';
      if (file) handleHexFileSelected(file);
    });
    $('flashBinAddr').addEventListener('change', () => rebaseLoadedBinIfNeeded(false));
    $('flashBinAddr').addEventListener('keydown', (ev) => {
      if (ev.key === 'Enter') {
        ev.preventDefault();
        rebaseLoadedBinIfNeeded(false);
      }
    });
    $('hexDropZone').addEventListener('dragover', (ev) => {
      ev.preventDefault();
      $('hexDropZone').classList.add('dragover');
    });
    $('hexDropZone').addEventListener('dragleave', () => $('hexDropZone').classList.remove('dragover'));
    $('hexDropZone').addEventListener('drop', (ev) => {
      ev.preventDefault();
      $('hexDropZone').classList.remove('dragover');
      if (ev.dataTransfer && ev.dataTransfer.files && ev.dataTransfer.files[0]) {
        handleHexFileSelected(ev.dataTransfer.files[0]);
      }
    });

    $('btnJumpPullAlgo').addEventListener('click', () => {
      $('algoRepoCard').scrollIntoView({ behavior: 'smooth', block: 'start' });
      $('algoSearchInput').focus();
    });

    // Chip selector & 3-tier auto-algorithm resolution
    $('flashChipFilter').addEventListener('input', () => {
      renderChipSelector($('flashChipFilter').value);
    });
    $('flashChipFilter').addEventListener('keydown', (ev) => {
      if (ev.key === 'Enter') {
        ev.preventDefault();
        const typed = $('flashChipFilter').value.trim();
        if (!typed) return;
        const opts = Array.from($('flashChipSelect').options).filter((o) => o.value);
        const low = typed.toLowerCase();
        const exact = opts.find((o) => o.value.toLowerCase() === low);
        const filteredMatch = exact || opts.find((o) => o.value.toLowerCase().includes(low) || o.textContent.toLowerCase().includes(low));
        const target = filteredMatch ? filteredMatch.value : typed;
        state.flash.selectedChipId = target;
        renderChipSelector(typed);
        $('flashChipSelect').value = target;
        selectChipAndResolveAlgo(target, true, false);
      }
    });
    $('flashChipSelect').addEventListener('change', () => {
      const val = $('flashChipSelect').value;
      selectChipAndResolveAlgo(val, true, false);
    });
    $('btnResolveChipAlgo').addEventListener('click', () => {
      const typed = $('flashChipFilter').value.trim();
      const selVal = $('flashChipSelect').value;
      const val = selVal || typed;
      if (!val) { toast('请先选择目标芯片型号或输入型号名', 'warn'); return; }
      selectChipAndResolveAlgo(val, true, false);
    });

    // HEX Viewer & Target Flash Readback events
    document.querySelectorAll('#hexViewSourceSeg .seg-btn').forEach((b) => {
      b.addEventListener('click', () => {
        state.flash.hexView.source = b.dataset.src === 'read' ? 'read' : 'loaded';
        state.flash.hexView.segIndex = 0;
        state.flash.hexView.offset = 0;
        fetchHexView();
      });
    });
    document.querySelectorAll('#hexViewModeSeg .seg-btn').forEach((b) => {
      b.addEventListener('click', () => {
        state.flash.hexView.mode = b.dataset.mode === 'ihex' ? 'ihex' : 'dump';
        fetchHexView();
      });
    });
    $('btnReadChipFlash').addEventListener('click', readChipFlash);
    $('btnExportHex').addEventListener('click', () => exportHexBuffer('hex'));
    $('btnExportBin').addEventListener('click', () => exportHexBuffer('bin'));
    $('btnUseReadAsLoaded').addEventListener('click', async () => {
      try {
        const res = await api('/api/flash/use-read-as-loaded', {
          method: 'POST',
          body: { mode: state.flash.hexView.mode || 'dump' },
        });
        const img = res.image;
        state.flash.loadedImage = img;
        renderLoadedFirmwareCard(img, res.crc32, res.segmentCount, true);
        state.flash.hexView.source = 'loaded';
        if (res.hexView) renderHexViewport(res.hexView);
        toast('已将芯片读出固件载入待烧录区，可直接烧录到其他目标板', 'ok');
      } catch (e) { toast(e.message, 'err'); }
    });
    $('btnHexCopyPage').addEventListener('click', async () => {
      const d = state.flash.hexView.lastData;
      if (!d || d.empty) return;
      let text = '';
      if (d.mode === 'ihex') {
        text = (d.ihexLines || []).join('\n');
      } else {
        text = (d.rows || []).map((r) => {
          const pairs = (r.bytesHex || '').match(/.{1,2}/g) || [];
          return `${fmtHexAddr(r.address)}: ${pairs.join(' ').padEnd(47, ' ')}  | ${r.ascii || ''}`;
        }).join('\n');
      }
      await navigator.clipboard.writeText(text);
      toast('已复制当前页 HEX 数据', 'ok');
    });
    $('hexViewSegSelect').addEventListener('change', () => {
      state.flash.hexView.segIndex = parseInt($('hexViewSegSelect').value, 10) || 0;
      state.flash.hexView.offset = 0;
      fetchHexView();
    });
    $('btnHexPrev').addEventListener('click', () => {
      state.flash.hexView.offset = Math.max(0, state.flash.hexView.offset - state.flash.hexView.limit);
      fetchHexView();
    });
    $('btnHexNext').addEventListener('click', () => {
      state.flash.hexView.offset += state.flash.hexView.limit;
      fetchHexView();
    });
    $('btnHexJump').addEventListener('click', () => {
      const addr = $('hexJumpAddr').value.trim();
      if (!addr) { toast('请输入跳转地址（例如 0x08001000）', 'warn'); return; }
      fetchHexView({ addr });
    });
    $('hexJumpAddr').addEventListener('keydown', (ev) => {
      if (ev.key === 'Enter') { ev.preventDefault(); $('btnHexJump').click(); }
    });
    $('btnHexFind').addEventListener('click', () => {
      const q = $('hexFindInput').value.trim();
      if (!q) { toast('请输入要查找的十六进制字节（如 DE AD BE EF）', 'warn'); return; }
      const same = q.toLowerCase() === state.flash.hexView.lastFindQuery.toLowerCase();
      state.flash.hexView.lastFindQuery = q;
      const d = state.flash.hexView.lastData;
      const curOff = (same && d && d.highlightOff >= 0) ? d.highlightOff : state.flash.hexView.offset;
      fetchHexView({ find: q, offset: curOff, after: same ? '1' : '0' });
    });
    $('hexFindInput').addEventListener('keydown', (ev) => {
      if (ev.key === 'Enter') { ev.preventDefault(); $('btnHexFind').click(); }
    });
    $('btnHexSkipFF').addEventListener('click', () => {
      fetchHexView({ skipFF: '1' });
    });
    $('btnStartFlash').addEventListener('click', startHexFlash);
    $('btnCancelFlash').addEventListener('click', async () => {
      try {
        await api('/api/flash/cancel', { method: 'POST' });
        toast('已发送取消请求', 'warn');
      } catch (e) { toast(e.message, 'err'); }
    });

    let algoSearchTimer = null;
    $('algoSearchInput').addEventListener('input', () => {
      clearTimeout(algoSearchTimer);
      const q = $('algoSearchInput').value.trim();
      if (/^https?:\/\//i.test(q)) return;
      algoSearchTimer = setTimeout(async () => {
        try {
          const r = await api(`/api/algos/list?q=${encodeURIComponent(q)}`);
          renderPackCatalog(r.catalog || []);
        } catch (_) {}
      }, 180);
    });

    $('algoSearchInput').addEventListener('keydown', (ev) => {
      if (ev.key === 'Enter') {
        ev.preventDefault();
        $('btnPullDirectUrl').click();
      }
    });

    $('btnPullDirectUrl').addEventListener('click', async () => {
      const q = $('algoSearchInput').value.trim();
      const btn = $('btnPullDirectUrl');
      if (/^https?:\/\//i.test(q)) {
        btn.disabled = true;
        btn.textContent = '拉取中...';
        state.flash.pullingAlgo = true;
        $('algoDirHint').textContent = `正在从链接按需拉取算法：${q} ...`;
        try {
          const res = await api('/api/algos/pull', {
            method: 'POST',
            body: { packIdOrUrl: q, filter: $('algoFilterInput').value.trim() },
          });
          state.flash.algos = res.algos || [];
          renderAlgoDropdowns();
          toast(`已从链接拉取 ${(res.pulled || []).length} 个烧录算法！`, 'ok');
        } catch (e) { toast(e.message, 'err'); }
        finally {
          state.flash.pullingAlgo = false;
          if (state.flash.algoDir) $('algoDirHint').textContent = `本地算法缓存目录：${state.flash.algoDir}`;
          btn.disabled = false;
          btn.textContent = '检索 / 直接拉取';
        }
        return;
      }
      try {
        let r = await api(`/api/algos/list?q=${encodeURIComponent(q)}`);
        let catalog = r.catalog || [];
        if (q && !catalog.length && !state.flash.pidxSynced) {
          btn.disabled = true;
          btn.textContent = '同步索引...';
          try {
            await api('/api/algos/refresh-index', { method: 'POST' });
            state.flash.pidxSynced = true;
            r = await api(`/api/algos/list?q=${encodeURIComponent(q)}`);
            catalog = r.catalog || [];
          } catch (_) {}
          finally {
            btn.disabled = false;
            btn.textContent = '检索 / 直接拉取';
          }
        }
        renderPackCatalog(catalog);
      } catch (e) { toast(e.message, 'err'); }
    });

    $('btnScanLocalKeil').addEventListener('click', async () => {
      try {
        const r = await api('/api/algos/scan-local', { method: 'POST' });
        state.flash.algos = r.algos || [];
        renderAlgoDropdowns();
        toast(`已从本机 Keil / Arm Packs 导入 ${(r.imported || []).length} 个 .FLM 算法！`, 'ok');
      } catch (e) { toast(e.message, 'err'); }
    });

    $('btnImportAlgoFile').addEventListener('click', () => $('algoFileInput').click());
    $('algoFileInput').addEventListener('change', async (ev) => {
      const file = ev.target.files && ev.target.files[0];
      ev.target.value = '';
      if (!file) return;
      try {
        toast(`正在上传解析 ${file.name} (${(file.size / 1024 / 1024).toFixed(1)} MB) ...`, 'info');
        const fd = new FormData();
        fd.append('file', file, file.name);
        const resp = await fetch('/api/algos/import', {
          method: 'POST',
          headers: { 'X-Session-Token': SESSION_TOKEN },
          body: fd,
        });
        const r = await resp.json().catch(() => ({ error: `HTTP ${resp.status}` }));
        if (!resp.ok || r.error) {
          throw new Error(r.error || `导入失败 (HTTP ${resp.status})`);
        }
        state.flash.algos = r.algos || [];
        renderAlgoDropdowns();
        toast(`成功导入 ${(r.imported || []).length} 个 .FLM 烧录算法！`, 'ok');
      } catch (e) { toast(e.message, 'err'); }
    });

    $('btnRefreshPidx').addEventListener('click', async () => {
      const btn = $('btnRefreshPidx');
      btn.disabled = true;
      btn.textContent = '同步中...';
      try {
        const r = await api('/api/algos/refresh-index', { method: 'POST' });
        state.flash.pidxSynced = true;
        renderPackCatalog(r.catalog || []);
        toast(`已同步官方 CMSIS-Pack 索引（共 ${r.count} 个芯片包，可输入任意型号搜索）`, 'ok');
      } catch (e) { toast(e.message, 'err'); }
      finally { btn.disabled = false; btn.textContent = '同步 Keil 官方全量索引 (1000+)'; }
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
      if (data.flash) {
        state.flash.algoDir = data.flash.algoDir || '';
        state.flash.chips = data.flash.chips || [];
        state.flash.algos = data.flash.algos || [];
        renderChipSelector('');
        renderUsbProbes(data.flash.usbProbes || []);
        renderAlgoDropdowns();
        renderPackCatalog(data.flash.catalog || []);
        if (data.flash.loadedImage) {
          state.flash.loadedImage = data.flash.loadedImage;
          renderLoadedFirmwareCard(
            data.flash.loadedImage,
            data.flash.loadedImage.crc32,
            data.flash.loadedImage.segmentCount,
            false
          );
        }
        if (data.flash.readImage) {
          state.flash.readImage = data.flash.readImage;
        }
        if (data.flash.hasLoaded || data.flash.hasRead) {
          state.flash.hexView.source = data.flash.hasLoaded ? 'loaded' : 'read';
          fetchHexView();
        }
      }
      connectSSE();
      runDiag(true);
    } catch (e) {
      toast('初始化失败：' + e.message, 'err');
    }
    setInterval(updateUptime, 1000);
  }

  init();
})();
