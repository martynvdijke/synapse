// Authelia tab logic
import type { AutheliaStatusResponse, AutheliaInstanceJSON, AutheliaAlert, TempAccessRule, WhitelistResponse, AutheliaSyncResult, AutheliaSyncInstanceResult } from './types';
import { esc, apiFetch, emptyRow } from './api';
import { toast } from './toast';

// ─── Instance Selector ──────────────────────────────────────────

var autheliaInstances: AutheliaInstanceJSON[] = [];
var selectedInstanceId: number | null = null;

export function loadAutheliaInstanceSelector(): void {
    apiFetch('/api/authelia-instances').then(function(r){return r.json() as Promise<AutheliaInstanceJSON[]>;}).then(function(instances) {
        autheliaInstances = instances || [];
        var sel = document.getElementById('auth-instance-selector') as HTMLSelectElement;
        if (!sel) return;
        sel.innerHTML = '<option value="">All Instances</option>'
            + (autheliaInstances.map(function(inst) {
                return '<option value="' + inst.id + '">' + esc(inst.name) + '</option>';
            }).join(''));
        // Restore from URL hash
        var hash = window.location.hash;
        var match = hash.match(/authelia-instance=(\d+)/);
        if (match) {
            var id = parseInt(match[1], 10);
            if (autheliaInstances.some(function(i) { return i.id === id; })) {
                sel.value = '' + id;
                selectedInstanceId = id;
            }
        }
        loadAutheliaDashboard();
    }).catch(function() {
        // If instances can't be loaded, still try to render the dashboard
        loadAutheliaDashboard();
    });
}

export function onInstanceSelectorChange(): void {
    var sel = document.getElementById('auth-instance-selector') as HTMLSelectElement;
    var val = sel ? sel.value : '';
    selectedInstanceId = val ? parseInt(val, 10) : null;
    // Persist to URL hash
    if (selectedInstanceId) {
        window.location.hash = 'authelia-instance=' + selectedInstanceId;
    } else {
        window.location.hash = '';
    }
    loadAutheliaDashboard();
}

function getInstanceQueryParam(): string {
    return selectedInstanceId ? '?instance_id=' + selectedInstanceId : '';
}

export function getSelectedInstanceId(): number {
    return selectedInstanceId || 0;
}

export function loadAutheliaDashboard(): void {
    loadAutheliaStatus();
    loadAutheliaAlerts();
    loadAutheliaTempAccess();
    loadAutheliaWhitelist();
}

function setAutheliaConfigured(configured: boolean): void {
    var pane = document.getElementById('tab-authelia');
    if (pane) pane.setAttribute('data-authelia-configured', configured ? 'true' : 'false');
    var details = document.getElementById('authelia-detail-grid');
    if (details) details.classList.toggle('d-none', !configured);
}

export function loadAutheliaStatus(): void {
    var qs = getInstanceQueryParam();
    apiFetch('/api/authelia/status' + qs).then(function(r){return r.json() as Promise<AutheliaStatusResponse>;}).then(function(d) {
        if (!d.configured) {
            document.getElementById('auth-domain-count')!.textContent = '—';
            document.getElementById('auth-coverage')!.textContent = '—';
            document.getElementById('auth-open-alerts')!.textContent = '—';
            setAutheliaConfigured(false);
            document.getElementById('auth-coverage-tbody')!.innerHTML = '<tr><td colspan="4" class="empty-state auth-empty-cell">'
                + '<div class="auth-empty-title">Authelia not configured</div>'
                + '<p class="small text-muted mb-3">Add an Authelia instance in Settings to compare NPM proxy hosts against your access rules.</p>'
                + '<button type="button" class="btn btn-outline-primary btn-sm" data-action="switch-tab" data-tab="tab-btn-settings">Open Settings</button>'
                + '</td></tr>';
            return;
        }
        if (d.error) {
            document.getElementById('auth-domain-count')!.textContent = '\u26A0';
            document.getElementById('auth-coverage')!.textContent = '\u26A0';
            document.getElementById('auth-open-alerts')!.textContent = '\u26A0';
            setAutheliaConfigured(true);
            document.getElementById('auth-coverage-tbody')!.innerHTML = emptyRow(4, 'Error loading config: ' + esc(d.error));
            return;
        }
        setAutheliaConfigured(true);

        document.getElementById('auth-domain-count')!.textContent = '' + (d.domains ? d.domains.length : 0);

        var instanceLabel = d.instance_name ? ' (' + esc(d.instance_name) + ')' : (d.instance_count ? ' (' + d.instance_count + ' instances)' : '');
        document.getElementById('auth-coverage')!.textContent = (d.matched ? d.matched.length : 0) + '/' + (d.npm_cnames ? d.npm_cnames.length : 0) + instanceLabel;
        document.getElementById('auth-open-alerts')!.textContent = '' + (d.open_alerts || 0);

        var tbody = document.getElementById('auth-coverage-tbody')!;
        var npmTotal = d.npm_cnames ? d.npm_cnames.length : 0;
        if (npmTotal === 0) { tbody.innerHTML = emptyRow(4, 'No NPM proxy hosts found'); return; }

        var matchedMap: Record<string, boolean> = {};
        (d.matched || []).forEach(function(c) { matchedMap[c] = true; });

        tbody.innerHTML = (d.npm_cnames || []).map(function(cname) {
            var isCovered = matchedMap[cname];
            return '<tr>'
                + '<td data-label="CNAME"><code>' + esc(cname) + '</code></td>'
                + '<td data-label="Container">—</td>'
                + '<td data-label="Coverage">' + (isCovered ? '<span class="badge bg-success">\u2713 Covered</span>' : '<span class="badge bg-danger">\u2717 Missing</span>') + '</td>'
                + '<td data-label="Policy">' + (isCovered ? 'Existing rule' : '<span class="text-warning">\u26A0 No rule found</span>') + '</td>'
                + '</tr>';
        }).join('');
    });
}

export function loadAutheliaAlerts(): void {
    var qs = getInstanceQueryParam();
    apiFetch('/api/authelia/alerts' + qs).then(function(r){return r.json() as Promise<AutheliaAlert[]>;}).then(function(alerts) {
        var tbody = document.getElementById('auth-alerts-tbody')!;
        if (!alerts || !alerts.length) { tbody.innerHTML = emptyRow(4, 'No alerts'); return; }
        tbody.innerHTML = alerts.map(function(a) {
            var sevBadge = a.severity === 'error' ? 'bg-danger' : a.severity === 'warning' ? 'bg-warning text-dark' : 'bg-info';
            var sevIcon = a.severity === 'error' ? '\u2717' : a.severity === 'warning' ? '\u26A0' : '\u2139';
            return '<tr>'
                + '<td data-label="CNAME"><code>' + esc(a.cname) + '</code></td>'
                + '<td data-label="Message" class="small">' + esc(a.message) + '</td>'
                + '<td data-label="Severity"><span class="badge ' + sevBadge + '">' + sevIcon + ' ' + esc(a.severity) + '</span></td>'
                + '<td data-label="Action">' + (a.status === 'open'
                    ? '<button class="btn btn-outline-success btn-sm" data-action="resolve-alert" data-id="' + a.id + '">Resolve</button>'
                    : '<span class="text-muted">' + esc(a.status) + '</span>') + '</td>'
                + '</tr>';
        }).join('');
    });
}

export function resolveAlert(id: number): void {
    apiFetch('/api/authelia/alerts/' + id + '/resolve', { method: 'POST' })
        .then(function(r){return r.json();})
        .then(function() { toast('Alert resolved', 'success'); loadAutheliaAlerts(); loadAutheliaStatus(); })
        .catch(function(err: unknown) { if (err instanceof Error && err.message === 'not authenticated') return; toast('Failed to resolve alert', 'error'); });
}

export function loadAutheliaTempAccess(): void {
    var qs = getInstanceQueryParam();
    apiFetch('/api/authelia/temp-access' + qs).then(function(r){return r.json() as Promise<TempAccessRule[]>;}).then(function(rules) {
        var tbody = document.getElementById('auth-temp-tbody')!;
        if (!rules || !rules.length) { tbody.innerHTML = emptyRow(5, 'No temporary access rules'); return; }
        tbody.innerHTML = rules.map(function(r) {
            var statusBadge = r.status === 'active' ? 'bg-success' : r.status === 'expired' ? 'bg-secondary' : 'bg-danger';
            var statusIcon = r.status === 'active' ? '\u25CF' : r.status === 'expired' ? '\u2717' : '\u26A0';
            return '<tr>'
                + '<td data-label="IP"><code>' + esc(r.ip) + '</code></td>'
                + '<td data-label="Reason" class="small">' + esc(r.reason) + '</td>'
                + '<td data-label="Expires" class="small">' + (r.expires_at ? new Date(r.expires_at).toLocaleString() : '—') + '</td>'
                + '<td data-label="Status"><span class="badge ' + statusBadge + '">' + statusIcon + ' ' + esc(r.status) + '</span></td>'
                + '<td data-label="Action">' + (r.status === 'active'
                    ? '<button class="btn btn-outline-danger btn-sm" data-action="revoke-temp-access" data-id="' + r.id + '">Revoke</button>'
                    : '—') + '</td>'
                + '</tr>';
        }).join('');
    });
}

export function revokeTempAccess(id: number): void {
    apiFetch('/api/authelia/temp-access/' + id + '/revoke', { method: 'POST' })
        .then(function(r){return r.json();})
        .then(function() { toast('Access rule revoked', 'success'); loadAutheliaTempAccess(); })
        .catch(function(err: unknown) { if (err instanceof Error && err.message === 'not authenticated') return; toast('Failed to revoke rule', 'error'); });
}

export function loadAutheliaWhitelist(): void {
    var tbody = document.getElementById('auth-whitelist-tbody');
    if (!tbody) return;
    var tb = tbody;
    var qs = getInstanceQueryParam();
    apiFetch('/api/authelia/whitelist' + qs)
        .then(function(r) { return r.json() as Promise<WhitelistResponse & { error?: string }>; })
        .then(function(d) {
            if (d.error) {
                tb.innerHTML = emptyRow(2, d.error);
                return;
            }
            var entries = d.entries || [];
            if (!entries.length) { tb.innerHTML = emptyRow(2, 'No allowlist entries'); return; }
            tb.innerHTML = entries.map(function(ip) {
                return '<tr>'
                    + '<td data-label="IP / CIDR"><code>' + esc(ip) + '</code></td>'
                    + '<td data-label="Action"><button type="button" class="btn btn-outline-danger btn-sm" data-action="remove-whitelist-ip" data-ip="' + esc(ip) + '">Remove</button></td>'
                    + '</tr>';
            }).join('');
        })
        .catch(function() {
            tb.innerHTML = emptyRow(2, 'Could not load allowlist');
        });
}

export function addWhitelistIP(): void {
    var input = document.getElementById('wl-ip') as HTMLInputElement | null;
    if (!input) return;
    var inputEl = input;
    var ip = inputEl.value.trim();
    if (!ip) { toast('IP address or CIDR is required', 'error'); return; }
    apiFetch('/api/authelia/whitelist', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ ip: ip, instance_id: getSelectedInstanceId() }),
    })
        .then(function(r) { return r.json() as Promise<{ error?: string; status?: string }>; })
        .then(function(d) {
            if (d.error) { toast(d.error, 'error'); return; }
            toast(d.status === 'exists' ? 'IP already allowlisted' : 'IP added to allowlist', 'success');
            inputEl.value = '';
            loadAutheliaWhitelist();
        })
        .catch(function(err: unknown) { if (err instanceof Error && err.message === 'not authenticated') return; toast('Failed to add allowlist entry', 'error'); });
}

export function removeWhitelistIP(ip: string): void {
    apiFetch('/api/authelia/whitelist/remove', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ ip: ip, instance_id: getSelectedInstanceId() }),
    })
        .then(function(r) { return r.json() as Promise<{ error?: string; status?: string }>; })
        .then(function(d) {
            if (d.error) { toast(d.error, 'error'); return; }
            toast('Removed from allowlist', 'success');
            loadAutheliaWhitelist();
        })
        .catch(function(err: unknown) { if (err instanceof Error && err.message === 'not authenticated') return; toast('Failed to remove allowlist entry', 'error'); });
}

function renderSyncResult(d: AutheliaSyncResult, dryRun: boolean): void {
    var resultHtml = '<div class="alert ' + (dryRun ? 'alert-info' : 'alert-success') + ' p-2 mb-0">';
    if (d.error) {
        resultHtml += '<strong>Error:</strong> ' + esc(d.error);
        resultHtml += '</div>';
        document.getElementById('auth-sync-result')!.innerHTML = resultHtml;
        document.getElementById('auth-sync-result')!.classList.remove('d-none');
        return;
    }
    // Handle multi-instance response
    if (d.instances && d.instances.length > 0) {
        resultHtml += '<strong>' + (dryRun ? 'Dry Run Results' : 'Sync Results') + '</strong>: ' + d.instances.length + ' instance(s)';
        d.instances.forEach(function(inst: AutheliaSyncInstanceResult) {
            resultHtml += '<div class="mt-1"><strong>' + esc(inst.instance_name) + '</strong>: Added: ' + (inst.added || 0) + ', Skipped: ' + (inst.skipped || 0) + ', Alerted: ' + (inst.alerted || 0);
            if (inst.error) resultHtml += ' <span class="text-danger">(' + esc(inst.error) + ')</span>';
            resultHtml += '</div>';
            var instActions = inst.actions || [];
            if (instActions.length) {
                resultHtml += '<ul class="mb-0 mt-1 small">';
                instActions.forEach(function(a) { resultHtml += '<li>[' + esc(a.action) + '] ' + esc(a.cname) + (a.policy ? ' → ' + esc(a.policy) : '') + ': ' + esc(a.message) + '</li>'; });
                resultHtml += '</ul>';
            }
        });
    } else {
        // Single instance response
        resultHtml += '<strong>' + (dryRun ? 'Dry Run Results' : 'Sync Results') + '</strong>: Added: ' + (d.added || 0) + ', Skipped: ' + (d.skipped || 0) + ', Alerted: ' + (d.alerted || 0);
        var actions = d.actions || [];
        if (actions.length) {
            resultHtml += '<ul class="mb-0 mt-1 small">';
            actions.forEach(function(a) { resultHtml += '<li>[' + esc(a.action) + '] ' + esc(a.cname) + (a.policy ? ' → ' + esc(a.policy) : '') + ': ' + esc(a.message) + '</li>'; });
            resultHtml += '</ul>';
        }
    }
    resultHtml += '</div>';
    document.getElementById('auth-sync-result')!.innerHTML = resultHtml;
    document.getElementById('auth-sync-result')!.classList.remove('d-none');
}

export function runAutheliaSync(dryRun: boolean): void {
    var btn = document.getElementById(dryRun ? 'btn-auth-dryrun' : 'btn-auth-sync') as HTMLButtonElement;
    btn.disabled = true;
    var orig = btn.innerHTML;
    btn.innerHTML = '<span class="spinner-sm"></span> ' + (dryRun ? 'Dry running...' : 'Syncing...');

    var qs = getInstanceQueryParam();
    apiFetch('/api/authelia/sync' + qs, { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ dry_run: dryRun }) })
        .then(function(r){return r.json() as Promise<AutheliaSyncResult>;})
        .then(function(d) {
            renderSyncResult(d, dryRun);
            loadAutheliaStatus(); loadAutheliaAlerts();
            if (!dryRun && !d.error) toast('Sync completed', 'success');
            if (d.error) toast('Sync error: ' + d.error, 'error');
        })
        .catch(function(err: unknown) { if (err instanceof Error && err.message === 'not authenticated') return; toast('Sync failed', 'error'); })
        .finally(function() { btn.disabled = false; btn.innerHTML = orig; });
}
