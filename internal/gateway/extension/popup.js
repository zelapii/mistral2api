const $ = (id) => document.getElementById(id);

function setStatus(msg, bad) {
  const el = $('status');
  el.textContent = msg;
  el.className = bad ? 'bad' : '';
}

async function cookieHeader() {
  const cookies = await chrome.cookies.getAll({domain: 'mistral.ai'});
  return cookies.map((c) => `${c.name}=${c.value}`).join('; ');
}

async function importCookies() {
  const gateway = $('gateway').value.trim().replace(/\/+$/, '');
  const key = $('key').value.trim();
  if (!gateway) return setStatus('Gateway URL is required', true);
  await chrome.storage.local.set({gateway, key, label: $('label').value.trim()});
  setStatus('Reading cookies...');
  const cookie = await cookieHeader();
  if (!cookie) return setStatus('No mistral.ai cookies found - log in first', true);
  try {
    const resp = await fetch(gateway + '/admin/accounts', {
      method: 'POST',
      headers: {'content-type': 'application/json', 'x-api-key': key},
      body: JSON.stringify({label: $('label').value.trim(), cookie}),
    });
    const body = await resp.json().catch(() => ({}));
    if (!resp.ok) return setStatus('Failed: ' + (body.error || ('HTTP ' + resp.status)), true);
    setStatus('Imported ' + (body.accounts || []).length + ' account(s)');
  } catch (e) {
    setStatus('Failed: ' + e.message, true);
  }
}

async function copyCookies() {
  const header = await cookieHeader();
  if (!header) return setStatus('No mistral.ai cookies found', true);
  await navigator.clipboard.writeText(header);
  setStatus('Cookie header copied');
}

(async function init() {
  const s = await chrome.storage.local.get(['gateway', 'key', 'label']);
  $('gateway').value = s.gateway || 'http://127.0.0.1:18611';
  $('key').value = s.key || '';
  $('label').value = s.label || '';
  $('import').addEventListener('click', importCookies);
  $('copy').addEventListener('click', copyCookies);
})();
