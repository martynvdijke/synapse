// Admin audit-log viewer: account/auth events and mutating operations,
// newest first, with filters and pagination.
import { apiFetch, esc } from './api';
import { toast } from './toast';

export interface AuditEntryJSON {
    id: number;
    created_at: string;
    actor_type: string;
    actor_id: string;
    actor_username: string;
    actor_role: string;
    auth_method: string;
    ip: string;
    user_agent: string;
    action: string;
    entity_type: string;
    entity_id: string;
    summary: string;
    metadata: string;
    outcome: string;
    http_status: number;
}

interface AuditResponse {
    entries?: AuditEntryJSON[];
    total?: number;
    limit?: number;
    offset?: number;
    error?: string;
}

const PAGE_SIZE = 50;
let initialized = false;
let offset = 0;
let total = 0;

function inputValue(id: string): string {
    var el = document.getElementById(id) as HTMLInputElement | HTMLSelectElement | null;
    return el ? el.value.trim() : '';
}

function formatDate(value: string): string {
    if (!value) return '—';
    var d = new Date(value);
    return isNaN(d.getTime()) ? value : d.toLocaleString();
}

function prettyMetadata(raw: string): string {
    if (!raw) return '{}';
    try {
        return JSON.stringify(JSON.parse(raw), null, 2);
    } catch {
        return raw;
    }
}

function outcomeBadge(outcome: string): string {
    var cls = outcome === 'success' ? 'bg-success'
        : outcome === 'denied' ? 'bg-warning text-dark'
            : 'bg-danger';
    return '<span class="badge ' + cls + '">' + esc(outcome || 'unknown') + '</span>';
}

function renderEntries(entries: AuditEntryJSON[]): void {
    var tbody = document.getElementById('audit-tbody');
    if (!tbody) return;
    if (!entries.length) {
        tbody.innerHTML = '<tr><td colspan="8" class="text-center text-muted py-3">No audit entries match these filters.</td></tr>';
        return;
    }
    var html = '';
    entries.forEach(function(e) {
        var actor = e.actor_username || (e.actor_id ? 'account #' + e.actor_id : e.actor_type || 'anonymous');
        var actorMeta = [e.actor_type, e.actor_role, e.auth_method].filter(function(x) { return !!x; }).join(' · ');
        var entity = e.entity_type ? esc(e.entity_type) + (e.entity_id ? ' #' + esc(e.entity_id) : '') : '—';
        html += '<tr>'
            + '<td class="text-nowrap small">' + esc(formatDate(e.created_at)) + '</td>'
            + '<td class="small"><strong>' + esc(actor) + '</strong><div class="text-muted">' + esc(actorMeta) + '</div></td>'
            + '<td class="small"><code>' + esc(e.ip || '—') + '</code></td>'
            + '<td class="small"><code>' + esc(e.action) + '</code></td>'
            + '<td class="small">' + entity + '</td>'
            + '<td class="small">' + esc(e.summary) + '</td>'
            + '<td class="small text-nowrap">' + outcomeBadge(e.outcome)
            + (e.http_status ? ' <span class="text-muted">' + e.http_status + '</span>' : '') + '</td>'
            + '<td class="small"><details><summary class="text-muted">details</summary>'
            + '<pre class="small mb-0 mt-1" style="white-space:pre-wrap;word-break:break-word;">' + esc(prettyMetadata(e.metadata)) + '</pre>'
            + (e.user_agent ? '<div class="text-muted mt-1">UA: ' + esc(e.user_agent) + '</div>' : '')
            + '</details></td>'
            + '</tr>';
    });
    tbody.innerHTML = html;
}

function renderPager(): void {
    var info = document.getElementById('audit-page-info');
    var prev = document.getElementById('btn-audit-prev') as HTMLButtonElement | null;
    var next = document.getElementById('btn-audit-next') as HTMLButtonElement | null;
    var shown = Math.min(offset + PAGE_SIZE, total);
    if (info) {
        info.textContent = total === 0
            ? 'No entries'
            : 'Showing ' + (offset + 1) + '–' + shown + ' of ' + total;
    }
    if (prev) prev.disabled = offset <= 0;
    if (next) next.disabled = offset + PAGE_SIZE >= total;
}

export function loadAudit(resetOffset?: boolean): void {
    if (resetOffset) offset = 0;
    var params = new URLSearchParams();
    var filters: Array<[string, string]> = [
        ['actor', 'audit-filter-actor'],
        ['action', 'audit-filter-action'],
        ['entity_type', 'audit-filter-entity-type'],
        ['ip', 'audit-filter-ip'],
        ['status', 'audit-filter-status'],
        ['from', 'audit-filter-from'],
        ['to', 'audit-filter-to'],
    ];
    filters.forEach(function(pair) {
        var v = inputValue(pair[1]);
        if (v) params.set(pair[0], v);
    });
    params.set('limit', String(PAGE_SIZE));
    params.set('offset', String(offset));

    var tbody = document.getElementById('audit-tbody');
    if (tbody) {
        tbody.innerHTML = '<tr><td colspan="8" class="text-center text-muted py-3">Loading audit entries…</td></tr>';
    }
    apiFetch('/api/audit?' + params.toString())
        .then(function(r) {
            return r.json().then(function(body: AuditResponse) {
                if (!r.ok) {
                    if (r.status === 403) {
                        if (tbody) tbody.innerHTML = '<tr><td colspan="8" class="text-center text-muted py-3">Administrator access is required to view the audit log.</td></tr>';
                        return;
                    }
                    throw new Error(body && body.error ? body.error : 'Could not load audit log');
                }
                return body;
            });
        })
        .then(function(body?: AuditResponse) {
            if (!body) return;
            total = typeof body.total === 'number' ? body.total : 0;
            renderEntries(Array.isArray(body.entries) ? body.entries : []);
            renderPager();
        })
        .catch(function(err: unknown) {
            if (err instanceof Error && err.message === 'not authenticated') return;
            var msg = err instanceof Error ? err.message : 'Could not load audit log';
            if (tbody) tbody.innerHTML = '<tr><td colspan="8" class="text-center text-danger py-3">' + esc(msg) + '</td></tr>';
            toast(msg, 'error');
        });
}

export function initAuditTab(): void {
    if (initialized) return;
    initialized = true;
    var apply = document.getElementById('btn-audit-apply');
    if (apply) apply.addEventListener('click', function() { loadAudit(true); });
    var refresh = document.getElementById('btn-audit-refresh');
    if (refresh) refresh.addEventListener('click', function() { loadAudit(false); });
    var reset = document.getElementById('btn-audit-reset');
    if (reset) {
        reset.addEventListener('click', function() {
            ['audit-filter-actor', 'audit-filter-action', 'audit-filter-entity-type', 'audit-filter-ip', 'audit-filter-status', 'audit-filter-from', 'audit-filter-to'].forEach(function(id) {
                var el = document.getElementById(id) as HTMLInputElement | HTMLSelectElement | null;
                if (el) el.value = '';
            });
            loadAudit(true);
        });
    }
    var prev = document.getElementById('btn-audit-prev');
    if (prev) prev.addEventListener('click', function() {
        offset = Math.max(0, offset - PAGE_SIZE);
        loadAudit(false);
    });
    var next = document.getElementById('btn-audit-next');
    if (next) next.addEventListener('click', function() {
        if (offset + PAGE_SIZE < total) {
            offset += PAGE_SIZE;
            loadAudit(false);
        }
    });
}
