// SSE connection for sync progress
import type { ProgressEvent } from './types';
import { refreshDue } from './eink';

function num(v: unknown): number {
    return typeof v === 'number' && isFinite(v) ? v : 0;
}

// Heartbeats and empty `data: {}` messages arrive before/while a sync runs.
// Only payloads carrying at least one progress field should touch the UI.
export function isProgressPayload(p: unknown): p is ProgressEvent {
    if (!p || typeof p !== 'object' || Array.isArray(p)) return false;
    var r = p as Record<string, unknown>;
    return r.status !== undefined
        || r.message !== undefined
        || r.total !== undefined
        || r.current !== undefined
        || r.added !== undefined
        || r.skipped !== undefined
        || r.failed !== undefined;
}

function resetSyncState(): void {
    var dockerBtn = document.getElementById('btn-docker') as HTMLButtonElement | null;
    var npmBtn = document.getElementById('btn-npm') as HTMLButtonElement | null;
    if (dockerBtn) dockerBtn.disabled = false;
    if (npmBtn) npmBtn.disabled = false;
    var statusEl = document.getElementById('stat-status');
    if (statusEl) statusEl.innerHTML = '<span class="badge bg-secondary">Idle</span>';
}

export function connectSSE(): void {
    var retryDelay = 1000;
    function connect() {
        var es = new EventSource('/api/sync/progress');
        es.onmessage = function(e: MessageEvent) {
            retryDelay = 1000;
            var payload: unknown;
            try {
                payload = JSON.parse(e.data);
            } catch {
                return;
            }
            if (!isProgressPayload(payload)) return;
            var p = payload;

            var area = document.getElementById('progress-area');
            if (!area) return;
            area.classList.add('active');
            area.setAttribute('data-status', p.status || 'running');

            var total = num(p.total);
            var current = num(p.current);
            var pct = total > 0 ? Math.round((current / total) * 100) : 0;
            if (pct < 0) pct = 0;
            if (pct > 100) pct = 100;

            var bar = document.getElementById('progress-bar');
            if (bar) {
                bar.style.width = pct + '%';
                bar.setAttribute('aria-valuenow', String(pct));
            }
            var pctEl = document.getElementById('progress-pct');
            if (pctEl) pctEl.textContent = pct + '%';

            var msgEl = document.getElementById('progress-msg');
            if (msgEl) {
                msgEl.textContent = p.message || (p.status === 'completed' ? 'Sync complete' : 'Syncing\u2026');
            }
            var addedEl = document.getElementById('count-added');
            if (addedEl) addedEl.textContent = String(num(p.added));
            var skippedEl = document.getElementById('count-skipped');
            if (skippedEl) skippedEl.textContent = String(num(p.skipped));
            var failedEl = document.getElementById('count-failed');
            if (failedEl) failedEl.textContent = String(num(p.failed));

            if (p.status === 'completed' || p.status === 'completed_with_errors' || p.status === 'error') {
                resetSyncState();
                if (typeof refreshAll === 'function' && refreshDue()) setTimeout(refreshAll, 500);
            }
        };
        es.onerror = function() {
            es.close();
            setTimeout(connect, retryDelay);
            retryDelay = Math.min(retryDelay * 2, 30000);
        };
    }
    connect();
}

// forward ref (set by main.js)
var refreshAll: () => void;
export function setRefreshAll(fn: () => void) { refreshAll = fn; }
