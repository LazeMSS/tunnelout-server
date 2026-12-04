// tunnelOut dashboard: an overview of the server and its tunnels (admin login) or one tunnel
// (that tunnel's login). Plain JavaScript without libraries.
//
// Everything that comes from the server - tunnel names, request URLs, headers sent by visitors,
// whois answers - is put on the page as text (textContent, never innerHTML), so it can not
// inject markup or scripts into the dashboard.
'use strict';

(() => {
	const REFRESH_MS = 15000;
	// The server's rule for reserved subdomains.
	const HOSTNAME_RE = /^(?:[a-z0-9][a-z0-9-]{4,63}[a-z0-9]|[a-z0-9]{4,63})$/;
	const SVG_NS = 'http://www.w3.org/2000/svg';

	const state = {
		// The server sets authType=client for a tunnel's own login; the API decides what is allowed.
		isAdmin: getCookie('authType') !== 'client',
		siteTitle: document.title.replace(/: dashboard$/, ''),
		view: '',
		tunnelId: '',
		timer: null,
		refresh: null,
		busy: 0,
		clientsEnabled: null, // null: not known yet
		editFields: { hostname: { type: 'text', name: 'Hostname', required: true } },
		sort: { key: 'status', dir: 1 },
		newestAgents: {},
		showOffline: (() => { try { return localStorage.getItem('tunnelout-offline') === '1'; } catch (e) { return false; } })(),
		editorData: {},
		errorFromRefresh: false,
	};

	const $ = (sel, root = document) => root.querySelector(sel);

	/* ---------------------------------------------------------------------------------------- */
	/* DOM helpers                                                                              */

	// el creates an element. props: class, text, on: {event: fn}, data: {...}; booleans set
	// properties (hidden, required), other values attributes. Children are nodes or text.
	function el(tag, props, ...children) {
		const node = document.createElement(tag);
		for (const [k, v] of Object.entries(props || {})) {
			if (v === undefined || v === null || v === false) continue;
			if (k === 'class') node.className = v;
			else if (k === 'text') node.textContent = v;
			else if (k === 'on') for (const [ev, fn] of Object.entries(v)) node.addEventListener(ev, fn);
			else if (k === 'data') Object.assign(node.dataset, v);
			else if (typeof v === 'boolean') node[k] = v;
			else node.setAttribute(k, v);
		}
		for (const c of children.flat()) {
			if (c === null || c === undefined || c === false) continue;
			node.append(c instanceof Node ? c : String(c));
		}
		return node;
	}

	function icon(name) {
		const svg = document.createElementNS(SVG_NS, 'svg');
		svg.setAttribute('class', 'icon');
		svg.setAttribute('aria-hidden', 'true');
		const use = document.createElementNS(SVG_NS, 'use');
		use.setAttribute('href', '#i-' + name);
		svg.append(use);
		return svg;
	}

	function iconButton(name, title, onClick, cls = '') {
		return el('button', { type: 'button', class: 'icon-btn ' + cls, title, 'aria-label': title, on: { click: onClick } }, icon(name));
	}

	// withMark returns text as nodes with every match of query (lowercase) wrapped in <mark>.
	function withMark(text, query) {
		text = String(text ?? '');
		if (!query) return [text];
		const out = [];
		const lower = text.toLowerCase();
		let from = 0;
		for (let at = lower.indexOf(query); at !== -1; at = lower.indexOf(query, from)) {
			out.push(text.slice(from, at), el('mark', { text: text.slice(at, at + query.length) }));
			from = at + query.length;
		}
		out.push(text.slice(from));
		return out;
	}

	/* ---------------------------------------------------------------------------------------- */
	/* Formatting                                                                               */

	const numberFormat = new Intl.NumberFormat();

	function fmtNum(n) {
		return typeof n === 'number' ? numberFormat.format(n) : String(n ?? '');
	}

	function fmtDuration(seconds) {
		const s = Math.max(0, Math.floor(Number(seconds) || 0));
		const d = Math.floor(s / 86400), h = Math.floor(s % 86400 / 3600), m = Math.floor(s % 3600 / 60);
		if (d) return `${d}d ${h}h`;
		if (h) return `${h}h ${m}m`;
		if (m) return `${m}m ${s % 60}s`;
		return `${s}s`;
	}

	function fmtAgo(ms) {
		if (!ms) return '—';
		const seconds = (Date.now() - ms) / 1000;
		return seconds < 5 ? 'just now' : fmtDuration(seconds) + ' ago';
	}

	function fmtDate(ms) {
		return ms ? new Date(ms).toLocaleString() : '—';
	}

	function fmtBytes(bytes) {
		const units = ['B', 'KB', 'MB', 'GB', 'TB'];
		let v = Number(bytes) || 0, i = 0;
		while (v >= 1024 && i < units.length - 1) { v /= 1024; i++; }
		return (i ? v.toFixed(1) : v) + ' ' + units[i];
	}

	// humanize turns api keys (snake_case, camelCase) into labels.
	const LABELS = {
		ip_adr: 'IP address', ip: 'IP', url: 'URL', pid: 'PID', cpus: 'CPUs', os: 'OS',
		keep_alive: 'Keep-alive', keep_alive_ms: 'Keep-alive (ms)', go_version: 'Go version',
		numGC: 'GC runs', cpu_usage: 'CPU usage', load_avg: 'Load average', ipaddress: 'IP address',
		clientvalid: 'Client valid', kicksameip: 'Kick same IP', nohttpredir: 'No HTTP redirect',
		free_mem: 'Free memory', total_mem: 'Total memory', mem: 'Memory', exec: 'Executable', self: 'Command line',
	};

	function humanize(key) {
		if (Object.hasOwn(LABELS, key)) return LABELS[key];
		const s = String(key).replace(/_/g, ' ').replace(/([a-z0-9])([A-Z])/g, '$1 $2').toLowerCase();
		return s.charAt(0).toUpperCase() + s.slice(1);
	}

	// fmtValue formats one api value for a key/value list; path is the parent object's key.
	function fmtValue(key, v, path) {
		if (v === null || v === undefined || v === '') return '—';
		if (typeof v === 'boolean') return v ? 'Yes' : 'No';
		if (Array.isArray(v)) return v.length ? v.map((x) => (typeof x === 'object' ? JSON.stringify(x) : String(x))).join(', ') : '—';
		if (/uptime$/i.test(key)) return fmtDuration(v);
		if (/^(lastActivity|connected_at|reqTime)$/.test(key)) return fmtDate(v);
		if (path === 'mem' && typeof v === 'number' && key !== 'numGC') return fmtBytes(v);
		// ids and ports read wrong with thousands separators
		if (typeof v === 'number') return /port|pid/i.test(key) ? String(v) : fmtNum(v);
		return String(v);
	}

	// versionText is "version 1.0.0 (a0208bf)": the commit shows which build is deployed.
	function versionText(p) {
		if (!p || !p.version) return '';
		return 'version ' + p.version + (p.revision ? ` (${p.revision})` : '');
	}

	function parseMB(s) {
		return Number(String(s ?? '').replace(/\s*MB$/i, '')) || 0;
	}

	function level(pct) {
		return pct >= 90 ? 'bad' : pct >= 75 ? 'warn' : '';
	}

	function meter(pct, cls) {
		if (cls === undefined) cls = level(pct);
		const bar = el('span');
		bar.style.width = Math.max(0, Math.min(100, pct)) + '%';
		return el('div', { class: 'meter ' + cls, role: 'meter', 'aria-valuenow': Math.round(pct), 'aria-valuemin': 0, 'aria-valuemax': 100 }, bar);
	}

	/* ---------------------------------------------------------------------------------------- */
	/* Server access                                                                            */

	// api fetches JSON (or text). It returns null on failure and shows the error in the banner
	// unless quiet is set; api.status holds the last HTTP status.
	async function api(url, opts = {}, quiet = false) {
		setBusy(1);
		try {
			const res = await fetch(url, { credentials: 'same-origin', ...opts });
			api.status = res.status;
			const isJson = (res.headers.get('content-type') || '').includes('application/json');
			const data = isJson ? await res.json() : await res.text();
			if (!res.ok) {
				const msg = (data && (data.errorMsg || data.message)) || '';
				throw new Error(`${res.status} ${res.statusText}${msg ? ': ' + msg : ''}`);
			}
			return data;
		} catch (err) {
			if (!quiet) showError(`${opts.method || 'GET'} ${url} failed`, err.message);
			return null;
		} finally {
			setBusy(-1);
		}
	}

	function sendJSON(url, method, payload) {
		return api(url, { method, headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(payload) });
	}

	function setBusy(delta) {
		state.busy += delta;
		$('#updated').classList.toggle('busy', state.busy > 0);
	}

	function markUpdated() {
		$('#updated').textContent = 'Updated ' + new Date().toLocaleTimeString();
		if (state.errorFromRefresh) {
			$('#banner').hidden = true;
			state.errorFromRefresh = false;
		}
	}

	function showError(message, tech, fromRefresh = false) {
		$('#bannerMsg').textContent = message;
		$('#bannerTech').textContent = tech || '';
		$('#bannerTime').textContent = new Date().toLocaleTimeString();
		$('#banner').hidden = false;
		state.errorFromRefresh = fromRefresh;
	}

	// schedule runs fn now and then every REFRESH_MS while the page is visible.
	async function schedule(fn) {
		clearInterval(state.timer);
		state.refresh = fn;
		state.timer = setInterval(() => { if (!document.hidden) fn(); }, REFRESH_MS);
		await fn();
	}

	async function loadUserFields() {
		if (!state.isAdmin) return;
		// Optional extra client fields, as in the node server: dashboard/userfields.json.
		const extra = await api('userfields.json', {}, true);
		if (extra && typeof extra === 'object') Object.assign(state.editFields, extra);
	}

	/* ---------------------------------------------------------------------------------------- */
	/* Navigation                                                                               */

	function route() {
		const m = location.pathname.match(/\/dashboard\/c\/([^/]+)/);
		if (m) showTunnel(decodeURIComponent(m[1]));
		else if (state.isAdmin) showAdmin();
	}

	function navigate(path) {
		if (location.pathname !== path) history.pushState(null, '', path);
		route();
	}

	function tunnelPath(id) {
		return '/dashboard/c/' + encodeURIComponent(id) + '/';
	}

	function setCrumbs(items) {
		const nav = $('#crumbs');
		nav.replaceChildren();
		items.forEach((item, i) => {
			nav.append(icon('chevron'));
			if (item.path && i < items.length - 1) {
				nav.append(el('a', { href: item.path, text: item.text, on: { click: (e) => { e.preventDefault(); navigate(item.path); } } }));
			} else {
				nav.append(el('span', { class: 'current', text: item.text }));
			}
		});
	}

	function siteURL(id) {
		return '//' + id + '.' + location.host;
	}

	/* ---------------------------------------------------------------------------------------- */
	/* Shared pieces                                                                            */

	// kpi is one key figure. pct adds a meter; meterCls overrides its colour (default: by level).
	function kpi(label, value, sub, pct, meterCls) {
		return el('div', { class: 'kpi' },
			el('div', { class: 'kpi-label', text: label }),
			el('div', { class: 'kpi-value' }, value),
			sub ? el('div', { class: 'kpi-sub', text: sub, title: sub }) : null,
			pct === undefined ? null : meter(pct, meterCls));
	}

	// ipCell shows an address; the admin can look it up in the server's whois.
	function ipNode(ip, query = '') {
		if (!ip) return '—';
		const external = el('a', { href: 'https://www.whois.com/whois/' + encodeURIComponent(ip), target: '_blank', rel: 'noopener noreferrer', title: 'Whois on whois.com' }, icon('external'));
		if (!state.isAdmin) return el('span', null, withMark(ip, query), ' ', external);
		return el('span', null,
			el('button', { type: 'button', class: 'link-btn mono', title: 'Whois lookup', on: { click: () => whois(ip) } }, withMark(ip, query)),
			' ', external);
	}

	// kvList renders an object as a key/value list; nested objects become groups. With rawKeys
	// the keys are shown as they are (header names) instead of as labels.
	function kvList(obj, path = '', special = {}, rawKeys = false) {
		const dl = el('dl', { class: 'kv' });
		const add = (o, p) => {
			for (const [key, value] of Object.entries(o || {})) {
				if (value && typeof value === 'object' && !Array.isArray(value)) {
					dl.append(el('dt', { class: 'group', text: humanize(key) }));
					add(value, key);
					continue;
				}
				const custom = special[key] ? special[key](value, o) : undefined;
				dl.append(el('dt', { text: rawKeys ? key : humanize(key) }), el('dd', null, custom === undefined ? fmtValue(key, value, p) : custom));
			}
		};
		add(obj, path);
		return dl;
	}

	function detailsPanel(id, title, hint, body, open = false) {
		let d = document.getElementById(id);
		if (!d) {
			d = el('details', { class: 'panel details', id, open },
				el('summary', null, icon('chevron'), el('span', { text: title }), el('span', { class: 'hint' })),
				el('div', { class: 'details-body' }));
		}
		$('.hint', d).textContent = hint || '';
		$('.details-body', d).replaceChildren(body);
		return d;
	}

	function confirmBox(title, body, yesText = 'Yes') {
		const d = $('#confirmDialog');
		$('.dialog-title', d).textContent = title;
		$('.dialog-body', d).textContent = body;
		$('#confirmYes', d).textContent = yesText;
		d.returnValue = '';
		return new Promise((resolve) => {
			d.addEventListener('close', () => resolve(d.returnValue === 'yes'), { once: true });
			d.showModal();
		});
	}

	function infoBox(title, content) {
		const d = $('#infoDialog');
		$('.dialog-title', d).textContent = title;
		$('.dialog-scroll', d).replaceChildren(content);
		if (!d.open) d.showModal();
	}

	async function whois(ip) {
		const data = await api('/api/whoisip/' + encodeURIComponent(ip));
		if (!data) return;
		infoBox('Whois ' + ip, el('pre', { text: String(data.result ?? 'No answer').trim() }));
	}

	async function disconnect(id) {
		const ok = await confirmBox('Disconnect ' + id + '?', 'The tunnel is closed now. The client normally reconnects by itself within a few seconds.', 'Disconnect');
		if (!ok) return;
		if (await api('/api/tunnels/' + encodeURIComponent(id), { method: 'DELETE' }) !== null) {
			if (state.view === 'tunnel') navigate('/dashboard/');
			else state.refresh && state.refresh();
		}
	}

	/* ---------------------------------------------------------------------------------------- */
	/* Overview (admin)                                                                         */

	const tunnelColumns = [
		{ key: 'status', label: '', value: (r) => (r.online ? 0 : 1) },
		{ key: 'name', label: 'Tunnel', value: (r) => r.name },
		{ key: 'ip', label: 'IP address', value: (r) => r.ip },
		{ key: 'agent', label: 'Client', value: (r) => r.agent, cls: 'hide-sm' },
		{ key: 'sockets', label: 'Sockets', value: (r) => r.sockets, num: true },
		{ key: 'requests', label: 'Requests', value: (r) => r.requests, num: true, cls: 'hide-sm' },
		{ key: 'uptime', label: 'Uptime', value: (r) => r.uptime, num: true },
		{ key: 'last', label: 'Last activity', value: (r) => r.last ?? r.lastSeen, num: true },
	];

	function showAdmin() {
		state.view = 'admin';
		state.tunnelId = '';
		document.title = state.siteTitle + ': dashboard';
		setCrumbs([{ text: 'Overview', path: '/dashboard/' }]);

		const filter = el('input', { type: 'search', id: 'tunnelFilter', placeholder: 'Search tunnels', autocomplete: 'off',
			on: { input: () => state.lastStatus && renderTunnels() } });
		const manage = el('button', { type: 'button', class: 'btn', id: 'manageBtn', hidden: true, on: { click: () => openEditor() } },
			icon('users'), 'Manage clients');
		$('#view').replaceChildren(
			el('section', { class: 'kpis', id: 'kpis', 'aria-label': 'Key figures' }),
			el('section', { class: 'panel' },
				el('div', { class: 'panel-head' },
					el('h2', null, 'Tunnels ', el('span', { class: 'count', id: 'tunnelCount' })),
					el('div', { class: 'toolbar' }, el('label', { class: 'search' }, icon('search'), filter), manage)),
				el('div', { class: 'table-wrap' }, el('table', { class: 'table', id: 'tunnelTable' }, el('thead'), el('tbody')))),
			el('div', { id: 'details' }));
		schedule(refreshAdmin);
	}

	async function refreshAdmin() {
		const status = await api('/api/status', {}, true);
		if (state.view !== 'admin') return;
		if (!status) {
			showError('Could not load the server status', `${api.status || ''} - retrying every ${REFRESH_MS / 1000} seconds`, true);
			return;
		}
		state.lastStatus = status;
		state.clientsEnabled = !!(status.configuration && status.configuration.arguments && status.configuration.arguments.clientsFile);
		state.reserved = state.clientsEnabled ? await api('/api/clients/', {}, true) : null;
		if (state.view !== 'admin') return;
		$('#manageBtn').hidden = !state.clientsEnabled;
		renderKpis(status);
		renderTunnels();
		renderDetails(status);
		markUpdated();
	}

	function renderKpis(s) {
		const tunnels = Object.values(s.clients || {});
		const online = tunnels.length;
		const sum = (k) => tunnels.reduce((n, t) => n + (Number(t[k]) || 0), 0);
		const args = (s.configuration && s.configuration.arguments) || {};
		const os = s.os || {}, env = s.enviroment || {};
		const items = [];

		if (state.clientsEnabled && s.totalClients) {
			items.push(kpi('Tunnels online', [fmtNum(online), el('small', { text: ' / ' + fmtNum(s.totalClients) })], 'of the clients in the clients file', online / s.totalClients * 100, ''));
		} else {
			items.push(kpi('Tunnels online', fmtNum(online), args.publicServer ? 'public server' : 'connected'));
		}
		items.push(kpi('Sockets', fmtNum(sum('sockets')), `up to ${fmtNum(args.maxSockets || 0)} per tunnel`));
		items.push(kpi('Requests', fmtNum(sum('requests')), 'since the open tunnels connected'));
		items.push(kpi('Server uptime', fmtDuration(env.uptime), versionText(s.packinfo)));

		const total = parseMB(os.total_mem), free = parseMB(os.free_mem);
		if (total > 0) {
			const pct = (total - free) / total * 100;
			items.push(kpi('Memory', Math.round(pct) + '%', `${fmtNum(total - free)} of ${fmtNum(total)} MB used`, pct));
		} else if (env.mem) {
			items.push(kpi('Server memory', fmtBytes(env.mem.sys), 'taken by the server process'));
		}

		if (Array.isArray(os.load_avg) && os.load_avg.length && os.cpus) {
			const load = Number(os.load_avg[0]) || 0;
			items.push(kpi('Load', String(os.load_avg[0]), `${os.cpus} CPUs · 5m ${os.load_avg[1] ?? '-'} · 15m ${os.load_avg[2] ?? '-'}`, load / os.cpus * 100));
		} else if (os.cpus) {
			items.push(kpi('CPUs', fmtNum(os.cpus), os.platform || ''));
		}
		$('#kpis').replaceChildren(...items);
	}

	// tunnelRows merges the open tunnels with the reserved clients that are not connected.
	function tunnelRows() {
		const s = state.lastStatus;
		const rows = Object.entries(s.clients || {}).map(([name, t]) => ({
			name, online: true, ip: t.ip_adr, agent: t.agent || '', sockets: t.sockets ?? null,
			requests: t.requests ?? null, uptime: t.uptime, last: t.lastActivity,
		}));
		const reserved = state.reserved;
		if (reserved && !Array.isArray(reserved) && typeof reserved === 'object') {
			const seen = new Set(rows.map((r) => r.name));
			for (const entry of Object.values(reserved)) {
				const name = entry && entry.hostname;
				if (name && !seen.has(name)) {
					rows.push({ name, online: false, ip: '', agent: '', sockets: null, requests: null, uptime: null, last: null, lastSeen: entry.lastSeen || null });
					seen.add(name);
				}
			}
		}
		return rows;
	}

	// parseAgent splits a User-Agent like "tunnelout/1.1.0" into its name and version numbers.
	function parseAgent(agent) {
		const m = /^([\w.-]+)\/v?(\d+(?:\.\d+)*)/.exec(agent || '');
		return m ? { name: m[1], version: m[2], parts: m[2].split('.').map(Number) } : null;
	}

	function compareVersions(a, b) {
		for (let i = 0; i < Math.max(a.length, b.length); i++) {
			const d = (a[i] || 0) - (b[i] || 0);
			if (d) return d;
		}
		return 0;
	}

	// newestAgents maps each client program name to the newest version among the connected
	// tunnels: a tunnel below it runs an old client. No list of releases to keep up to date.
	function newestAgents(rows) {
		const newest = {};
		for (const r of rows) {
			const a = parseAgent(r.agent);
			if (a && (!newest[a.name] || compareVersions(a.parts, newest[a.name].parts) > 0)) newest[a.name] = a;
		}
		return newest;
	}

	// outdatedBy returns the newer version a row's client is behind, or ''.
	function outdatedBy(r) {
		const a = parseAgent(r.agent);
		const n = a && state.newestAgents[a.name];
		return n && compareVersions(a.parts, n.parts) < 0 ? n.version : '';
	}

	function sortRows(rows, columns) {
		const col = columns.find((c) => c.key === state.sort.key) || columns[0];
		const dir = state.sort.dir;
		return rows.sort((a, b) => {
			const va = col.value(a), vb = col.value(b);
			// empty values last, whatever the direction
			if (va === null || va === undefined || va === '') return (vb === null || vb === undefined || vb === '') ? a.name.localeCompare(b.name) : 1;
			if (vb === null || vb === undefined || vb === '') return -1;
			const cmp = typeof va === 'number' && typeof vb === 'number' ? va - vb : String(va).localeCompare(String(vb), undefined, { numeric: true });
			return cmp * dir || a.name.localeCompare(b.name);
		});
	}

	function sortHeader(columns, rerender) {
		return el('tr', null, columns.map((c) => {
			const sorted = state.sort.key === c.key;
			const th = el('th', {
				class: ['sortable', c.num ? 'num' : '', c.cls || ''].join(' ').trim(), scope: 'col', title: c.label ? 'Sort by ' + c.label.toLowerCase() : 'Sort by status',
				'aria-sort': sorted ? (state.sort.dir > 0 ? 'ascending' : 'descending') : null,
				on: { click: () => {
					state.sort = { key: c.key, dir: sorted ? -state.sort.dir : (c.num ? -1 : 1) };
					rerender();
				} },
			}, c.label);
			return th;
		}), el('th', null, el('span', { class: 'sr-only', text: 'Actions' })));
	}

	function renderTunnels() {
		const query = ($('#tunnelFilter').value || '').trim().toLowerCase();
		let rows = tunnelRows();
		const online = rows.filter((r) => r.online).length;
		const offline = rows.length - online;
		state.newestAgents = newestAgents(rows);
		const old = rows.filter((r) => outdatedBy(r)).length;
		$('#tunnelCount').textContent = [`${online} online`, offline ? `${offline} offline` : '', old ? `${old} on an old client` : '']
			.filter(Boolean).join(' · ');

		if (query) rows = rows.filter((r) => [r.name, r.ip, r.agent].some((v) => String(v || '').toLowerCase().includes(query)));
		sortRows(rows, tunnelColumns);
		// Offline clients are folded into one row unless shown, or unless a search is running.
		const hidden = query || state.showOffline ? 0 : offline;
		if (hidden) rows = rows.filter((r) => r.online);

		const table = $('#tunnelTable');
		$('thead', table).replaceChildren(sortHeader(tunnelColumns, renderTunnels));
		const out = rows.map((r) => tunnelRow(r, query));
		if (!rows.length) {
			const msg = query ? `No tunnels match “${query}”.` : 'No tunnels are connected.';
			out.push(el('tr', null, el('td', { colspan: tunnelColumns.length + 1, class: 'empty', text: msg })));
		}
		if (offline && !query) {
			const label = state.showOffline ? 'Hide offline clients' : `Show ${offline} offline client${offline === 1 ? '' : 's'}`;
			out.push(el('tr', { class: 'fold' }, el('td', { colspan: tunnelColumns.length + 1 },
				el('button', { type: 'button', class: 'link-btn', 'aria-expanded': String(state.showOffline), on: { click: () => {
					state.showOffline = !state.showOffline;
					try { localStorage.setItem('tunnelout-offline', state.showOffline ? '1' : '0'); } catch (e) { /* storage blocked */ }
					renderTunnels();
				} } }, icon('chevron'), label))));
		}
		$('tbody', table).replaceChildren(...out);
	}

	function agentCell(r, query) {
		const newer = outdatedBy(r);
		const td = el('td', { class: 'hide-sm dim', title: r.agent }, r.agent ? withMark(r.agent, query) : '—');
		if (newer) {
			td.title = `${r.agent}: other clients already run version ${newer}`;
			td.append(' ', el('span', { class: 'badge warn', text: 'update' }));
		}
		return td;
	}

	function tunnelRow(r, query) {
		const name = r.online
			? el('a', { class: 'name', href: tunnelPath(r.name), title: 'Show this tunnel', on: { click: (e) => { e.preventDefault(); navigate(tunnelPath(r.name)); } } }, withMark(r.name, query))
			: el('span', { class: 'name' }, withMark(r.name, query));
		const actions = el('td', { class: 'actions' });
		if (r.online) actions.append(el('a', { class: 'icon-btn', href: siteURL(r.name), target: '_blank', rel: 'noopener', title: 'Open the site', 'aria-label': 'Open the site' }, icon('external')));
		if (state.clientsEnabled) actions.append(iconButton('edit', 'Edit client', () => openEditor(r.name)));
		if (r.online) actions.append(iconButton('power', 'Disconnect', () => disconnect(r.name), 'danger'));

		return el('tr', { class: r.online ? '' : 'offline' },
			el('td', null, el('span', { class: 'dot' + (r.online ? ' on' : ''), title: r.online ? 'Online' : 'Offline (reserved, not connected)' })),
			el('td', null, name),
			el('td', null, r.online ? ipNode(r.ip, query) : '—'),
			agentCell(r, query),
			el('td', { class: 'num' }, r.sockets === null ? '—' : fmtNum(r.sockets)),
			el('td', { class: 'num hide-sm' }, r.requests === null ? '—' : fmtNum(r.requests)),
			el('td', { class: 'num' }, r.uptime === null ? '—' : fmtDuration(r.uptime)),
			r.online || !r.lastSeen
				? el('td', { class: 'num', title: r.last ? fmtDate(r.last) : '' }, r.last ? fmtAgo(r.last) : '—')
				: el('td', { class: 'num dim', title: 'Last online ' + fmtDate(r.lastSeen) }, 'seen ' + fmtAgo(r.lastSeen)),
			actions);
	}

	function renderDetails(s) {
		const os = s.os || {};
		const total = parseMB(os.total_mem), free = parseMB(os.free_mem);
		const special = {
			total_mem: (v) => (total > 0 ? el('div', null, v, meter((total - free) / total * 100)) : undefined),
			load_avg: (v) => (Array.isArray(v) && v.length ? `${v[0]} (1 min) · ${v[1] ?? '-'} (5 min) · ${v[2] ?? '-'} (15 min)` : undefined),
			self: (v) => el('code', { text: v }),
			exec: (v) => el('code', { text: v }),
		};
		const system = { operating_system: s.os, server_process: s.enviroment };
		const config = Object.assign({}, s.configuration);
		const args = config.arguments;
		delete config.arguments;

		const details = $('#details');
		const panels = [
			detailsPanel('d-system', 'System', [os.hostname, os.platform].filter(Boolean).join(' · '), kvList(system, '', special)),
			detailsPanel('d-config', 'Configuration', args && args.domain ? args.domain : '', kvList(Object.assign(config, args))),
			detailsPanel('d-package', 'Package', s.packinfo ? `${s.packinfo.name || ''} ${versionText(s.packinfo).replace(/^version /, '')}` : '', kvList(s.packinfo)),
		];
		if (!details.childElementCount) details.append(...panels);
	}

	/* ---------------------------------------------------------------------------------------- */
	/* One tunnel                                                                               */

	function showTunnel(id) {
		state.view = 'tunnel';
		state.tunnelId = id;
		document.title = state.siteTitle + ': ' + id;
		setCrumbs(state.isAdmin ? [{ text: 'Overview', path: '/dashboard/' }, { text: id }] : [{ text: id }]);

		const actions = el('div', { class: 'actions' },
			el('a', { class: 'btn', href: siteURL(id), target: '_blank', rel: 'noopener' }, icon('external'), 'Open site'));
		if (state.isAdmin) {
			actions.append(
				el('button', { type: 'button', class: 'btn', id: 'editTunnelBtn', hidden: true, on: { click: () => openEditor(id) } }, icon('edit'), 'Edit client'),
				el('button', { type: 'button', class: 'btn', on: { click: () => disconnect(id) } }, icon('power'), 'Disconnect'));
		}
		$('#view').replaceChildren(
			el('div', { class: 'page-head' },
				el('h1', { text: id + '.' + location.hostname }),
				el('span', { class: 'badge', id: 'tunnelState' }),
				actions),
			el('section', { class: 'kpis', id: 'kpis', 'aria-label': 'Key figures' }),
			el('div', { class: 'cols' },
				el('section', { class: 'panel' },
					el('div', { class: 'panel-head' }, el('h2', { text: 'Connection' })),
					el('div', { id: 'tunnelInfo' })),
				el('section', { class: 'panel' },
					el('div', { class: 'panel-head' }, el('h2', null, 'Last requests ', el('span', { class: 'count', id: 'requestCount' }))),
					el('div', { class: 'table-wrap' }, el('table', { class: 'table', id: 'requestTable' }, el('thead'), el('tbody'))))));
		schedule(refreshTunnel);
	}

	async function refreshTunnel() {
		const id = state.tunnelId;
		const data = await api('/api/tunnels/' + encodeURIComponent(id), {}, true);
		if (state.view !== 'tunnel' || state.tunnelId !== id) return;
		if (!data) {
			if (api.status === 404) {
				$('#tunnelState').className = 'badge';
				$('#tunnelState').textContent = 'Not connected';
				$('#kpis').replaceChildren(el('div', { class: 'kpi' }, el('div', { class: 'kpi-label', text: 'Status' }),
					el('div', { class: 'kpi-sub', text: 'The tunnel is not connected right now. This page updates when it is back.' })));
				markUpdated();
			} else {
				showError('Could not load the tunnel', `${api.status || ''} - retrying every ${REFRESH_MS / 1000} seconds`, true);
			}
			return;
		}
		if (state.isAdmin && state.clientsEnabled === null) {
			const s = await api('/api/status', {}, true);
			state.clientsEnabled = !!(s && s.configuration && s.configuration.arguments && s.configuration.arguments.clientsFile);
		}
		const btn = $('#editTunnelBtn');
		if (btn) btn.hidden = !state.clientsEnabled;
		renderTunnel(data);
		markUpdated();
	}

	function renderTunnel(data) {
		const b = data.basic || {}, st = data.stats || {};
		const badge = $('#tunnelState');
		badge.className = 'badge ' + (b.closed ? 'bad' : 'ok');
		badge.textContent = b.closed ? 'Closing' : 'Online';

		const items = [
			kpi('Sockets', fmtNum(st.connectedSockets ?? 0), `${fmtNum(st.idleSockets ?? 0)} idle, ready for requests`),
		];
		if (st.requests !== undefined) items.push(kpi('Requests', fmtNum(st.requests), 'since the tunnel connected'));
		items.push(
			kpi('Uptime', fmtDuration(b.uptime), 'since ' + fmtDate(b.connected_at)),
			kpi('Last activity', fmtAgo(b.lastActivity || st.lastActivity), fmtDate(b.lastActivity || st.lastActivity)));
		if (st.rejectedSockets) items.push(kpi('Rejected sockets', fmtNum(st.rejectedSockets), 'over the limit or from another network'));
		$('#kpis').replaceChildren(...items);

		const info = Object.assign({}, b);
		delete info.id;
		$('#tunnelInfo').replaceChildren(kvList(info, '', { ip_adr: (v) => ipNode(v), agent: (v) => el('code', { text: v || '—' }) }));
		renderRequests(Array.isArray(st.last10request) ? st.last10request : []);
	}

	function statusBadge(code) {
		const cls = code >= 500 ? 'bad' : code >= 400 ? 'warn' : code >= 200 && code < 300 ? 'ok' : '';
		return el('span', { class: 'badge ' + cls, text: code ? String(code) : '—' });
	}

	function renderRequests(list) {
		const table = $('#requestTable');
		$('#requestCount').textContent = list.length ? `(${list.length})` : '';
		$('thead', table).replaceChildren(el('tr', null,
			el('th', { text: 'Time' }), el('th', { text: 'Request' }), el('th', { text: 'Status' }),
			el('th', { class: 'hide-sm', text: 'From' }), el('th')));
		const tbody = $('tbody', table);
		if (!list.length) {
			tbody.replaceChildren(el('tr', null, el('td', { colspan: 5, class: 'empty', text: 'No requests yet.' })));
			return;
		}
		tbody.replaceChildren(...list.slice().reverse().map((r) => el('tr', null,
			el('td', { class: 'dim', title: fmtDate(r.reqTime) }, r.reqTime ? new Date(r.reqTime).toLocaleTimeString() : '—'),
			el('td', { class: 'wrap' }, el('strong', { text: (r.method || '') + ' ' }), el('code', { text: r.url || '' })),
			el('td', null, statusBadge(r.statusCode)),
			el('td', { class: 'hide-sm' }, ipNode(r.ip)),
			el('td', { class: 'actions' }, iconButton('list', 'Show headers', () => showRequest(r))))));
	}

	function showRequest(r) {
		const main = Object.assign({}, r);
		const headers = main.headers || {};
		delete main.headers;
		const asCode = Object.fromEntries(Object.keys(headers).map((k) => [k, (v) => el('code', { text: String(v) })]));
		const body = el('div', null, kvList(main, '', { ip: (v) => ipNode(v), url: (v) => el('code', { text: v }) }),
			el('h3', { class: 'kv-title', text: 'Headers' }), kvList(headers, 'headers', asCode, true));
		infoBox(`${r.method || ''} ${r.url || ''}`, body);
	}

	/* ---------------------------------------------------------------------------------------- */
	/* Client editor (clients file)                                                             */

	async function openEditor(editHostname) {
		const d = $('#clientEditor');
		if (!d.open) d.showModal();
		await loadEditorList(editHostname);
	}

	function showEditorList() {
		$('#editorForm').hidden = true;
		$('#editorList').hidden = false;
		$('#clientEditor .dialog-title').textContent = 'Clients';
	}

	async function loadEditorList(editHostname) {
		showEditorList();
		const table = $('#editorTable');
		const fields = Object.entries(state.editFields);
		$('tbody', table).replaceChildren(el('tr', null, el('td', { class: 'empty', text: 'Loading…' })));
		const data = await api('/api/clients/');
		if (!data) return;

		if (Array.isArray(data)) {
			// A plain list of client keys: there are no fields to edit.
			$('thead', table).replaceChildren();
			$('tbody', table).replaceChildren(el('tr', null, el('td', { class: 'empty wrap',
				text: 'The clients file is a plain list of client keys, which has nothing to edit here. Change it on the server, or use the {"key": {"hostname": ...}} form to reserve names.' })));
			$('#newClientBtn').hidden = true;
			return;
		}
		$('#newClientBtn').hidden = false;
		state.editorData = data;

		$('thead', table).replaceChildren(el('tr', null,
			el('th', { class: 'dot-col', title: 'Online' }), fields.map(([, f]) => el('th', { text: f.name || '' })), el('th')));
		// online first, then by name
		const byName = (e) => String(e.hostname || '');
		const entries = Object.entries(data).sort(([, a], [, b]) => (!!b.online - !!a.online) || byName(a).localeCompare(byName(b)));
		const rows = entries.map(([key, entry]) => {
			const tr = el('tr', { class: 'clickable', title: 'Edit client', on: { click: () => showEditorForm(entry, key) } },
				el('td', { class: 'dot-col' }, el('span', { class: 'dot' + (entry.online ? ' on' : ''),
					title: entry.online ? 'Online' : entry.lastSeen ? 'Offline, last online ' + fmtAgo(entry.lastSeen) : 'Offline' })),
				fields.map(([k]) => el('td', { class: k === 'hostname' ? 'name' : '', text: entry[k] === undefined ? '—' : String(entry[k]) })),
				el('td', { class: 'actions' }, iconButton('trash', 'Delete client', (e) => { e.stopPropagation(); deleteClient(entry.hostname); }, 'danger')));
			tr.dataset.search = Object.values(entry).join(' ').toLowerCase();
			return tr;
		});
		$('tbody', table).replaceChildren(...rows);
		if (!rows.length) $('tbody', table).replaceChildren(el('tr', null, el('td', { colspan: fields.length + 2, class: 'empty', text: 'No clients yet.' })));
		filterEditor();

		if (editHostname) {
			const hit = Object.entries(data).find(([, entry]) => entry.hostname === editHostname);
			if (hit) showEditorForm(hit[1], hit[0]);
		}
	}

	function filterEditor() {
		const q = $('#editorFilter').value.trim().toLowerCase();
		$('#editorTable tbody').querySelectorAll('tr[data-search]').forEach((tr) => { tr.hidden = !!q && !tr.dataset.search.includes(q); });
	}

	async function deleteClient(hostname) {
		if (!await confirmBox('Delete client ' + hostname + '?', 'Its key stops working and the name is no longer reserved. An open tunnel stays open until it disconnects.', 'Delete')) return;
		if (await api('/api/clients/' + encodeURIComponent(hostname), { method: 'DELETE' }) !== null) {
			await loadEditorList();
			state.refresh && state.refresh();
		}
	}

	function randomSecret(len = 24) {
		const chars = 'ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789';
		const bytes = crypto.getRandomValues(new Uint32Array(len));
		return Array.from(bytes, (b) => chars[b % chars.length]).join('');
	}

	function field(name, label, value, opts = {}) {
		const input = el('input', { id: 'f_' + name, name, type: opts.type || 'text', value: value ?? '', placeholder: opts.placeholder,
			required: !!opts.required, autocomplete: opts.autocomplete || 'off', class: opts.mono ? 'mono' : null, spellcheck: 'false' });
		const row = el('div', { class: 'row' }, input, opts.extra || null);
		return { input, node: el('div', { class: 'field' }, el('label', { for: input.id, text: label }), row,
			opts.help ? el('div', { class: 'help', text: opts.help }) : null, el('div', { class: 'error' })) };
	}

	// showEditorForm edits entry (key = its client key) or, with key null, creates a client.
	function showEditorForm(entry, key) {
		const isNew = key === null || key === undefined;
		entry = entry || {};
		$('#editorList').hidden = true;
		const form = $('#editorForm');
		form.hidden = false;
		form.classList.remove('validated');
		$('#clientEditor .dialog-title').textContent = isNew ? 'New client' : 'Client ' + (entry.hostname || '');

		const nodes = [];
		const inputs = {};
		for (const [k, f] of Object.entries(state.editFields)) {
			const fl = field(k, f.name || humanize(k), entry[k], { type: f.type, required: !!f.required,
				help: k === 'hostname' ? '4-63 lowercase letters, digits and dashes: the tunnel’s subdomain' : null });
			inputs[k] = fl.input;
			nodes.push(fl.node);
		}
		for (const [k, v] of Object.entries(entry)) {
			if (k === 'online' || k in state.editFields) continue;
			const fl = field(k, humanize(k), typeof v === 'object' ? JSON.stringify(v) : v);
			inputs[k] = fl.input;
			nodes.push(fl.node);
		}
		const gen = el('button', { type: 'button', class: 'btn', title: 'Generate a random secret', on: { click: () => { secret.input.value = randomSecret(); secret.input.dispatchEvent(new Event('input')); } } }, icon('shuffle'), 'Generate');
		const secret = field('newsecret', isNew ? 'Client key' : 'New client key', '', {
			required: isNew, mono: true, extra: gen, autocomplete: 'one-time-code',
			placeholder: isNew ? 'The key the client sends (TO_CLIENTKEY)' : 'Leave empty to keep the current key',
		});
		inputs.newsecret = secret.input;
		nodes.push(secret.node);
		$('.fields', form).replaceChildren(...nodes);

		const host = inputs.hostname;
		if (host) host.addEventListener('input', () => { host.value = host.value.toLowerCase(); });
		// after a failed save, a field's message clears as soon as it is edited
		for (const input of Object.values(inputs)) {
			input.addEventListener('input', () => {
				input.setCustomValidity('');
				const err = input.closest('.field').querySelector('.error');
				if (form.classList.contains('validated')) err.textContent = input.validity.valid ? '' : input.validationMessage;
			});
		}

		form.onsubmit = async (e) => {
			e.preventDefault();
			if (host) {
				const v = host.value.trim();
				const taken = Object.entries(state.editorData).some(([k2, en]) => k2 !== key && en.hostname === v);
				host.setCustomValidity(!HOSTNAME_RE.test(v) ? 'Use 4-63 lowercase letters, digits and dashes.' : taken ? 'Another client already has this name.' : '');
			}
			form.classList.add('validated');
			let ok = true;
			for (const input of Object.values(inputs)) {
				const err = input.closest('.field').querySelector('.error');
				err.textContent = input.validity.valid ? '' : input.validationMessage;
				ok = ok && input.validity.valid;
			}
			if (!ok) return;

			const payload = {};
			for (const [k, input] of Object.entries(inputs)) {
				if (input.value.trim() !== '') payload[k] = input.value.trim();
			}
			if (isNew) {
				payload.secret = payload.newsecret;
				delete payload.newsecret;
			} else {
				payload.secret = key;
			}
			const buttons = form.querySelectorAll('button');
			buttons.forEach((b) => { b.disabled = true; });
			const res = await sendJSON('/api/clients/' + encodeURIComponent(payload.hostname || entry.hostname || ''), 'POST', payload);
			buttons.forEach((b) => { b.disabled = false; });
			if (res !== null) {
				await loadEditorList();
				state.refresh && state.refresh();
			}
		};
		(inputs.hostname || secret.input).focus();
	}

	/* ---------------------------------------------------------------------------------------- */
	/* Start                                                                                    */

	function getCookie(name) {
		for (const part of document.cookie.split(';')) {
			const [k, ...v] = part.trim().split('=');
			if (k === name) return decodeURIComponent(v.join('='));
		}
		return '';
	}

	function setTheme(dark) {
		document.documentElement.dataset.theme = dark ? 'dark' : 'light';
		try { localStorage.setItem('tunnelout-theme', dark ? 'dark' : 'light'); } catch (e) { /* storage blocked */ }
		$('#themeBtn use').setAttribute('href', dark ? '#i-sun' : '#i-moon');
	}

	function start() {
		$('#themeBtn use').setAttribute('href', document.documentElement.dataset.theme === 'dark' ? '#i-sun' : '#i-moon');
		$('#themeBtn').addEventListener('click', () => setTheme(document.documentElement.dataset.theme !== 'dark'));
		$('#refreshBtn').addEventListener('click', () => state.refresh && state.refresh());
		$('#bannerClose').addEventListener('click', () => { $('#banner').hidden = true; });
		$('#brand').addEventListener('click', (e) => {
			e.preventDefault();
			navigate(state.isAdmin ? '/dashboard/' : tunnelPath(state.tunnelId || location.pathname.split('/')[3] || ''));
		});
		$('#editorFilter').addEventListener('input', filterEditor);
		$('#newClientBtn').addEventListener('click', () => showEditorForm(null, null));
		$('#editorBack').addEventListener('click', () => showEditorList());
		$('#clientEditor').addEventListener('close', () => { $('#editorFilter').value = ''; });
		// a click on the backdrop closes a dialog
		document.querySelectorAll('dialog').forEach((d) => d.addEventListener('click', (e) => { if (e.target === d) d.close(); }));
		document.addEventListener('visibilitychange', () => { if (!document.hidden && state.refresh) state.refresh(); });
		window.addEventListener('popstate', route);

		loadUserFields();
		route();
	}

	start();
})();
