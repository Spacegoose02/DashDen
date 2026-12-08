// DashDen: a frozen wall tablet looks just like a working one. When this
// screen loses the server (Wi-Fi drop, server restart, browser offline) for
// more than a few seconds, a small "Offline" badge says so and how old the
// data is. It goes away on its own when the connection comes back.
(function () {
    const GRACE_MS = 8000;
    let lostAt = null;
    let showTimer = null;
    let tickTimer = null;
    let badge = null;

    function ago(ms) {
        const m = Math.floor(ms / 60000);
        if (m < 1) return 'just now';
        if (m < 60) return m + 'm ago';
        const h = Math.floor(m / 60);
        return h < 24 ? h + 'h ago' : Math.floor(h / 24) + 'd ago';
    }

    function render() {
        if (!badge) {
            badge = document.createElement('div');
            badge.className = 'connection-badge';
            badge.setAttribute('role', 'status');
            badge.setAttribute('aria-live', 'polite');
            document.body.appendChild(badge);
        }
        badge.textContent = 'Offline · last update ' + ago(Date.now() - lostAt);
        badge.hidden = false;
    }

    function lost() {
        if (lostAt !== null) return;
        lostAt = Date.now();
        showTimer = setTimeout(() => {
            render();
            tickTimer = setInterval(render, 30000);
        }, GRACE_MS);
    }

    function back() {
        if (lostAt === null) return;
        lostAt = null;
        clearTimeout(showTimer);
        clearInterval(tickTimer);
        if (badge) badge.hidden = true;
    }

    document.addEventListener('dashden:live', (e) => (e.detail && e.detail.connected ? back() : lost()));
    window.addEventListener('offline', lost);
    window.addEventListener('online', () => {
        // With live updates on, wait for the stream to reconnect before clearing.
        if (!(typeof pageData !== 'undefined' && pageData.dynamicUpdateEnabled)) back();
    });
    if (navigator.onLine === false) lost();
})();
