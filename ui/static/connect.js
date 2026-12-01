/* The connect page: sign in if needed, then allow or refuse the app whose
   code is in the address (?code=), and list the apps connected to this
   account. Plain DOM: no HTML from the server or the app is ever parsed. */
(function () {
  'use strict';
  var root = document.getElementById('cx');
  var code = new URLSearchParams(location.search).get('code') || '';

  function el(tag, attrs, children) {
    var e = document.createElement(tag);
    Object.keys(attrs || {}).forEach(function (k) {
      if (k === 'class') e.className = attrs[k];
      else if (k === 'text') e.textContent = attrs[k];
      else e.setAttribute(k, attrs[k]);
    });
    (children || []).forEach(function (c) { if (c) e.append(c); });
    return e;
  }
  function api(method, path, body) {
    return fetch(path, {
      method: method,
      credentials: 'same-origin',
      headers: body ? { 'Content-Type': 'application/json' } : {},
      body: body ? JSON.stringify(body) : undefined,
    }).then(function (res) {
      return res.text().then(function (t) {
        var data = null;
        try { data = JSON.parse(t); } catch (e) { /* plain text */ }
        if (!res.ok) throw new Error((t || res.statusText).trim().slice(0, 300));
        return data;
      });
    });
  }
  function when(ms) {
    if (!ms) return '';
    var d = new Date(ms);
    return d.toLocaleDateString(undefined, { day: 'numeric', month: 'short', year: 'numeric' }) + ' ' + d.toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' });
  }
  function show() {
    root.replaceChildren(el('div', { class: 'cx-brand' }, [el('img', { src: '/static/icon.svg', alt: '' }), document.createTextNode('AI Hub')]));
    for (var i = 0; i < arguments.length; i++) if (arguments[i]) root.append(arguments[i]);
  }

  function signIn(err) {
    var name = el('input', { name: 'name', autocomplete: 'username', required: '' });
    var pw = el('input', { name: 'password', type: 'password', autocomplete: 'current-password', required: '' });
    var btn = el('button', { class: 'cx-btn primary', type: 'submit', text: 'Sign in' });
    var form = el('form', { class: 'cx-form' }, [
      el('label', {}, [document.createTextNode('Name'), name]),
      el('label', {}, [document.createTextNode('Password'), pw]),
      el('div', { class: 'cx-row' }, [btn]),
      err ? el('p', { class: 'cx-err', text: err }) : null,
    ]);
    form.addEventListener('submit', function (ev) {
      ev.preventDefault();
      btn.disabled = true;
      api('POST', '/api/auth/login', { name: name.value, password: pw.value }).then(start, function (e) { signIn(e.message); });
    });
    show(el('h1', { text: 'Sign in to connect an app' }), el('p', { class: 'cx-lead', text: 'Sign in with your AI Hub account. The app will chat as you.' }), form);
    name.focus();
  }

  function apps(user) {
    var box = el('section', { class: 'cx-apps' }, [el('h2', { text: 'Apps connected to your account' })]);
    api('GET', '/api/auth/clients').then(function (list) {
      if (!list || !list.length) {
        box.append(el('p', { class: 'cx-note', text: 'None yet.' }));
        return;
      }
      list.forEach(function (c) {
        var rm = el('button', { class: 'cx-btn small', type: 'button', text: 'Remove' });
        rm.addEventListener('click', function () {
          rm.disabled = true;
          api('DELETE', '/api/auth/clients/' + encodeURIComponent(c.id)).then(function () { row.remove(); }, function (e) { rm.disabled = false; alertText(e.message); });
        });
        var row = el('div', { class: 'cx-app' }, [
          el('div', { class: 'cx-app-main' }, [el('span', { text: c.name }), el('span', { class: 'cx-app-when', text: 'Connected ' + when(c.created) + ' · last used ' + when(c.last_used) })]),
          rm,
        ]);
        box.append(row);
      });
    }, function () { /* list unavailable: leave it out */ });
    box.append(el('p', { class: 'cx-note', text: 'Signed in as ' + user.name + '. Changing your password disconnects every app.' }));
    return box;
  }
  function alertText(t) { root.append(el('p', { class: 'cx-err', text: t })); }

  function askCode(user, err) {
    var input = el('input', { name: 'code', placeholder: 'BCDF-GHJK', autocomplete: 'off', spellcheck: 'false' });
    var btn = el('button', { class: 'cx-btn primary', type: 'submit', text: 'Continue' });
    var form = el('form', { class: 'cx-form' }, [el('label', {}, [document.createTextNode('The code the app shows'), input]), el('div', { class: 'cx-row' }, [btn]), err ? el('p', { class: 'cx-err', text: err }) : null]);
    form.addEventListener('submit', function (ev) {
      ev.preventDefault();
      code = input.value.trim();
      history.replaceState(null, '', '/connect?code=' + encodeURIComponent(code));
      approve(user);
    });
    show(el('h1', { text: 'Connect an app' }), el('p', { class: 'cx-lead', text: 'Type the code the app shows, such as the AI HUB browser extension.' }), form, apps(user));
  }

  function approve(user) {
    api('GET', '/api/auth/device?code=' + encodeURIComponent(code)).then(function (info) {
      var allow = el('button', { class: 'cx-btn primary', type: 'button', text: 'Allow' });
      var deny = el('button', { class: 'cx-btn', type: 'button', text: 'Don’t allow' });
      function decide(yes) {
        allow.disabled = deny.disabled = true;
        api('POST', '/api/auth/device/approve', { code: code, allow: yes }).then(function () {
          show(
            el('h1', { text: yes ? 'Connected' : 'Not connected' }),
            el('p', { class: 'cx-lead', text: yes ? '“' + info.name + '” can now chat as ' + user.name + '. You can close this tab and go back to the app.' : '“' + info.name + '” was not connected.' }),
            apps(user)
          );
        }, function (e) { askCode(user, e.message); });
      }
      allow.addEventListener('click', function () { decide(true); });
      deny.addEventListener('click', function () { decide(false); });
      show(
        el('h1', { text: 'Connect “' + info.name + '”?' }),
        el('p', { class: 'cx-lead', text: 'Check that the app shows this code:' }),
        el('div', { class: 'cx-code', text: info.code }),
        el('p', { class: 'cx-lead', text: 'It will chat as ' + user.name + ': with the models and documents you may use, and your chats. It can’t change AI Hub’s settings. You can remove it here at any time.' }),
        el('div', { class: 'cx-row' }, [allow, deny]),
        apps(user)
      );
      allow.focus();
    }, function (e) { askCode(user, e.message); });
  }

  function start() {
    api('GET', '/api/auth/me').then(function (me) {
      if (me && me.setup) {
        show(el('h1', { text: 'AI Hub isn’t set up yet' }), el('p', { class: 'cx-lead', text: 'Open AI Hub’s main page first and create the admin account.' }));
        return;
      }
      if (!me || !me.user) { signIn(); return; }
      if (code) approve(me.user); else askCode(me.user);
    }, function (e) { show(el('p', { class: 'cx-err', text: e.message })); });
  }
  start();
})();
