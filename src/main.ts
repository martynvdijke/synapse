// Synapse Dashboard — Entry point
import './dashboard.css';
import { initEink } from './eink';
import { toast, setLoading } from './toast';
import { connectSSE, setRefreshAll } from './sse';
import { loadStatus, refreshAll } from './stats';
import { loadDockerServices } from './docker';
import { loadKumaMonitors, setupMonitorEditListeners } from './kuma';
import { loadNPMProxies } from './npm';
import { loadHistory, loadEvents, runReconcile } from './history';
import { setupLinkEditorListeners } from './linkEditor';
import { installActions } from './actions';
import { apiFetch, logout } from './api';
import { showConfirmModal } from './modal';
import { loadSettings, saveSettings, loadKumaInstances, showKumaInstanceForm, hideKumaInstanceForm, saveKumaInstance, loadNPMInstances, showNPMInstanceForm, hideNPMInstanceForm, saveNPMInstance, loadAutheliaInstances, showAutheliaInstanceForm, hideAutheliaInstanceForm, saveAutheliaInstance } from './settings';
import { loadAutheliaInstanceSelector, loadAutheliaDashboard, loadAutheliaStatus, loadAutheliaAlerts, loadAutheliaTempAccess, resolveAlert, revokeTempAccess, runAutheliaSync, onInstanceSelectorChange, getSelectedInstanceId, addWhitelistIP } from './authelia';
import { initAdminSettings, loadAdminSettings } from './admin';
import { loadAlertRules, loadIncidents, saveAlertRule, resetAlertRuleForm } from './alerts';
import { setupLogFilters, loadLogs, connectLogSSE, toggleLogMeta, isLogsLoaded } from './logs';
import { initAuditTab, loadAudit } from './audit';
import { getVisibleTabButtons } from './tabVisibility';
import './tabVisibility';
import { initNotifications } from './notifications';
import { initTableFilters } from './tableFilter';

// Wire SSE refreshAll reference
setRefreshAll(refreshAll);
installActions();
initAdminSettings();
initAuditTab();
setupLinkEditorListeners();
setupMonitorEditListeners();
initEink();

// ─── Event listeners
document.getElementById('btn-docker')!.addEventListener('click', function() {
    showConfirmModal('Start Docker Compose sync?', 'Start Sync').then(function(ok) {
        if (ok) startSync('docker');
    });
});
document.getElementById('btn-npm')!.addEventListener('click', function() {
    showConfirmModal('Start NPM Proxy Hosts sync?', 'Start Sync').then(function(ok) {
        if (ok) startSync('npm');
    });
});
document.getElementById('btn-auth-dryrun')!.addEventListener('click', function() { runAutheliaSync(true); });
document.getElementById('btn-auth-sync')!.addEventListener('click', function() {
    showConfirmModal('Auto-add missing CNAMEs to Authelia config? This modifies the Authelia configuration file.', 'Sync').then(function(ok) {
        if (ok) runAutheliaSync(false);
    });
});
document.getElementById('btn-ta-submit')!.addEventListener('click', function() {
    var ip = (document.getElementById('ta-ip') as HTMLInputElement).value.trim();
    var reason = (document.getElementById('ta-reason') as HTMLInputElement).value.trim();
    var duration = (document.getElementById('ta-duration') as HTMLInputElement).value.trim();
    if (!ip) { toast('IP address is required', 'error'); return; }
    if (!duration) { toast('Duration is required', 'error'); return; }

    apiFetch('/api/authelia/temp-access', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ ip: ip, reason: reason, duration: duration, instance_id: getSelectedInstanceId() }) })
        .then(function(r){return r.json() as Promise<{error?: string}>;})
        .then(function(d: {error?: string}) { if (d.error) { toast(d.error, 'error'); return; } toast('Temp access rule added', 'success'); (document.getElementById('ta-ip') as HTMLInputElement).value = ''; (document.getElementById('ta-reason') as HTMLInputElement).value = ''; (document.getElementById('ta-duration') as HTMLInputElement).value = ''; loadAutheliaTempAccess(); })
        .catch(function(err: unknown) { if (err instanceof Error && err.message === 'not authenticated') return; toast('Failed to add rule', 'error'); });
});

var btnWlSubmit = document.getElementById('btn-wl-submit');
if (btnWlSubmit) btnWlSubmit.addEventListener('click', addWhitelistIP);

document.getElementById('btn-logout')!.addEventListener('click', logout);
document.getElementById('settings-form')!.addEventListener('submit', saveSettings);

// Kuma instance management
document.getElementById('btn-kuma-add')!.addEventListener('click', function() { showKumaInstanceForm(null); });
document.getElementById('btn-kuma-save')!.addEventListener('click', saveKumaInstance);
document.getElementById('btn-kuma-cancel')!.addEventListener('click', hideKumaInstanceForm);

// NPM instance management
document.getElementById('btn-npm-add')!.addEventListener('click', function() { showNPMInstanceForm(null); });
document.getElementById('btn-npm-save')!.addEventListener('click', saveNPMInstance);
document.getElementById('btn-npm-cancel')!.addEventListener('click', hideNPMInstanceForm);

// Authelia instance management
document.getElementById('btn-authelia-add')!.addEventListener('click', function() { showAutheliaInstanceForm(null); });
document.getElementById('btn-authelia-save')!.addEventListener('click', saveAutheliaInstance);
document.getElementById('btn-authelia-cancel')!.addEventListener('click', hideAutheliaInstanceForm);

// Alerts rule editor
document.getElementById('btn-alert-rule-save')!.addEventListener('click', saveAlertRule);
document.getElementById('btn-alert-rule-cancel')!.addEventListener('click', function() {
    resetAlertRuleForm();
    var collapse = bootstrap.Collapse.getInstance(document.getElementById('alert-rule-form')!);
    if (collapse) collapse.hide();
});
document.getElementById('incident-filter-status')!.addEventListener('change', loadIncidents);

// Authelia instance selector
document.getElementById('auth-instance-selector')!.addEventListener('change', onInstanceSelectorChange);

// Monitor detail panel close
document.getElementById('monitor-detail-close')!.addEventListener('click', function() {
    document.getElementById('monitor-detail-panel')!.classList.add('d-none');
});

// Clickable Docker stat card → switch to Docker tab (respects hidden tabs)
function activateDockerTab(): void {
    var tabBtn = document.getElementById('tab-btn-docker') as HTMLElement | null;
    if (!tabBtn) return;
    var li = tabBtn.closest('li') as HTMLElement | null;
    if (li && li.classList.contains('d-none')) {
        var visible = getVisibleTabButtons();
        if (!visible.length) return;
        tabBtn = visible[0];
    }
    var tab = bootstrap.Tab.getInstance(tabBtn) || new bootstrap.Tab(tabBtn);
    tab.show();
}
document.getElementById('stat-docker-card')!.addEventListener('click', activateDockerTab);
document.getElementById('stat-docker-card')!.addEventListener('keydown', function(e) {
    if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); activateDockerTab(); }
});

// Clickable Alerts stat card → switch to Alerts tab
function activateAlertsTab(): void {
    var tabBtn = document.getElementById('tab-btn-alerts') as HTMLElement | null;
    if (!tabBtn) return;
    var li = tabBtn.closest('li') as HTMLElement | null;
    if (li && li.classList.contains('d-none')) {
        var visible = getVisibleTabButtons();
        if (!visible.length) return;
        tabBtn = visible[0];
    }
    var tab = bootstrap.Tab.getInstance(tabBtn) || new bootstrap.Tab(tabBtn);
    tab.show();
}
document.getElementById('stat-alerts-card')!.addEventListener('click', activateAlertsTab);
document.getElementById('stat-alerts-card')!.addEventListener('keydown', function(e) {
    if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); activateAlertsTab(); }
});

// Clickable Authelia stat card → switch to Authelia tab
function activateAutheliaTab(): void {
    var tabBtn = document.getElementById('tab-btn-authelia') as HTMLElement | null;
    if (!tabBtn) return;
    var li = tabBtn.closest('li') as HTMLElement | null;
    if (li && li.classList.contains('d-none')) {
        var visible = getVisibleTabButtons();
        if (!visible.length) return;
        tabBtn = visible[0];
    }
    var tab = bootstrap.Tab.getInstance(tabBtn) || new bootstrap.Tab(tabBtn);
    tab.show();
}
var autheliaStatCard = document.getElementById('stat-authelia-card');
if (autheliaStatCard) {
    autheliaStatCard.addEventListener('click', activateAutheliaTab);
    autheliaStatCard.addEventListener('keydown', function(e) {
        if (e.key === 'Enter' || e.key === ' ') { e.preventDefault(); activateAutheliaTab(); }
    });
}

// ─── Freshness + global refresh ────────────────────────────────
var lastUpdatedAt = Date.now();
function updateFreshnessLabel(): void {
    var el = document.getElementById('last-updated');
    if (!el) return;
    var sec = Math.max(0, Math.round((Date.now() - lastUpdatedAt) / 1000));
    var label = sec < 10 ? 'Updated just now' : sec < 60 ? 'Updated ' + sec + 's ago' : 'Updated ' + Math.floor(sec / 60) + 'm ago';
    el.textContent = label;
}
function markUpdated(): void {
    lastUpdatedAt = Date.now();
    updateFreshnessLabel();
}
function reloadActiveTabData(): void {
    var active = document.querySelector('.nav-tabs .nav-link.active') as HTMLElement | null;
    var target = active ? active.getAttribute('data-bs-target') : null;
    switch (target) {
        case '#tab-docker': loadDockerServices(); break;
        case '#tab-kuma': loadKumaMonitors(); break;
        case '#tab-npm': loadNPMProxies(); break;
        case '#tab-history': loadHistory(); break;
        case '#tab-events': loadEvents(); break;
        case '#tab-authelia': loadAutheliaInstanceSelector(); break;
        case '#tab-alerts': loadAlertRules(); loadIncidents(); break;
        case '#tab-logs': loadLogs(false); break;
        case '#tab-audit': loadAudit(true); break;
        case '#tab-settings': loadSettings(); loadKumaInstances(); loadNPMInstances(); loadAutheliaInstances(); loadAdminSettings(); break;
        default: break;
    }
}
var globalRefreshBtn = document.getElementById('btn-global-refresh');
if (globalRefreshBtn) {
    globalRefreshBtn.addEventListener('click', function() {
        refreshAll();
        reloadActiveTabData();
        markUpdated();
        globalRefreshBtn!.classList.add('is-spinning');
        setTimeout(function() { globalRefreshBtn!.classList.remove('is-spinning'); }, 700);
    });
}
// Keep the sticky tab strip tucked directly under the (possibly wrapped) navbar.
function syncNavHeight(): void {
    var nav = document.querySelector('.app-navbar') as HTMLElement | null;
    if (!nav) return;
    document.documentElement.style.setProperty('--nav-h', nav.offsetHeight + 'px');
}
window.addEventListener('resize', syncNavHeight);
var navEl = document.querySelector('.app-navbar');
if (navEl && typeof ResizeObserver !== 'undefined') {
    new ResizeObserver(syncNavHeight).observe(navEl);
}
syncNavHeight();

setInterval(updateFreshnessLabel, 15000);
updateFreshnessLabel();

// Settings quick-nav chips (scroll to a section without changing the tab hash)
document.querySelectorAll<HTMLElement>('[data-scroll-to]').forEach(function(chip) {
    chip.addEventListener('click', function() {
        var id = chip.getAttribute('data-scroll-to');
        var target = id ? document.getElementById(id) : null;
        if (!target) return;
        var reduce = !!(window.matchMedia && window.matchMedia('(prefers-reduced-motion: reduce)').matches);
        target.scrollIntoView({ behavior: reduce ? 'auto' : 'smooth', block: 'start' });
        document.querySelectorAll('.settings-nav-chip').forEach(function(c) {
            c.classList.remove('is-active');
            c.removeAttribute('aria-current');
        });
        chip.classList.add('is-active');
        chip.setAttribute('aria-current', 'true');
    });
});

// Tab switching with focus management
function setupTabPanel(target: string): void {
    var pane = document.querySelector(target) as HTMLElement;
    if (pane) {
        pane.setAttribute('tabindex', '-1');
        var isActive = pane.classList.contains('show');
        if (isActive) pane.focus({ preventScroll: true });
    }
}
// Tab state is reflected in the URL hash (#tab-...) so a reload or shared
// link restores the same tab.
function tabButtonForHash(hash: string): HTMLElement | null {
    if (!hash || hash.indexOf('#tab-') !== 0) return null;
    var btn = document.getElementById('tab-btn-' + hash.slice(5)) as HTMLElement | null;
    if (!btn) return null;
    var li = btn.closest('li');
    if (li && li.classList.contains('d-none')) return null;
    return btn;
}

function showTabButton(btn: HTMLElement): void {
    if (btn.classList.contains('active')) return;
    var tab = bootstrap.Tab.getInstance(btn) || new bootstrap.Tab(btn);
    tab.show();
}

function restoreTabFromHash(): void {
    var btn = tabButtonForHash(window.location.hash);
    if (btn) showTabButton(btn);
}

document.querySelectorAll('[data-bs-toggle="tab"]').forEach(function(tab) {
    tab.addEventListener('shown.bs.tab', function(e: Event) {
        var target = (e.target as HTMLElement).getAttribute('data-bs-target')!;
        if (window.location.hash !== target) {
            try { history.replaceState(null, '', target); } catch { window.location.hash = target; }
        }
        // Keep the active tab visible inside the horizontally scrolling strip.
        var activeBtn = e.target as HTMLElement;
        if (activeBtn.scrollIntoView) {
            try { activeBtn.scrollIntoView({ block: 'nearest', inline: 'nearest' }); } catch { /* older browsers */ }
        }
        setupTabPanel(target);
        if (target === '#tab-docker') loadDockerServices();
        else if (target === '#tab-npm') loadNPMProxies();
        else if (target === '#tab-kuma') loadKumaMonitors();
        else if (target === '#tab-history') loadHistory();
        else if (target === '#tab-events') loadEvents();
        else if (target === '#tab-settings') { loadSettings(); loadKumaInstances(); loadNPMInstances(); loadAutheliaInstances(); loadAdminSettings(); }
        else if (target === '#tab-authelia') loadAutheliaInstanceSelector();
        else if (target === '#tab-alerts') { loadAlertRules(); loadIncidents(); }
        else if (target === '#tab-logs') {
            setupLogFilters();
            if (!isLogsLoaded()) { loadLogs(false); connectLogSSE(); }
        }
        else if (target === '#tab-audit') loadAudit(true);
    });
});

// WAI-ARIA keyboard navigation for tabs (skips hidden tabs)
document.querySelector('.nav-tabs')!.addEventListener('keydown', function(e) {
    var tabs = getVisibleTabButtons();
    var currentIdx = tabs.indexOf(document.activeElement as HTMLElement);
    if (currentIdx === -1) return;
    var ke = e as KeyboardEvent;
    var newIdx = currentIdx;
    switch (ke.key) {
        case 'ArrowRight':
            newIdx = (currentIdx + 1) % tabs.length;
            e.preventDefault();
            break;
        case 'ArrowLeft':
            newIdx = (currentIdx - 1 + tabs.length) % tabs.length;
            e.preventDefault();
            break;
        case 'Home':
            newIdx = 0;
            e.preventDefault();
            break;
        case 'End':
            newIdx = tabs.length - 1;
            e.preventDefault();
            break;
        default:
            return;
    }

    tabs[newIdx].focus();
    if (tabs[newIdx] !== document.activeElement) tabs[newIdx].click();
});

window.addEventListener('hashchange', function() {
    var btn = tabButtonForHash(window.location.hash);
    if (btn) showTabButton(btn);
});

// Initial load — restore the tab named in the URL hash, if any.
restoreTabFromHash();

// Initial load — refreshAll() calls loadStatus() (which fetches /api/status
// and /api/authelia/status) once, avoiding a duplicate status round trip.
refreshAll();

// Start SSE
connectSSE();

// Quick table filters (Docker / Kuma / NPM / History / Events)
initTableFilters();

// Notifications: bell menu, live stream, browser push
initNotifications();

// Helper: startSync (used by button handlers)
function startSync(source: string): void {
    (document.getElementById('btn-docker') as HTMLButtonElement).disabled = true;
    (document.getElementById('btn-npm') as HTMLButtonElement).disabled = true;
    document.getElementById('stat-status')!.innerHTML = '<span class="badge bg-primary">Running...</span>';
    toast('Sync started: ' + source, 'info');
    apiFetch('/api/sync/' + source, { method: 'POST' }).then(r => r.json()).then(function() {
    }).catch(function(err: unknown) {
        if (err instanceof Error && err.message === 'not authenticated') return;
        (document.getElementById('btn-docker') as HTMLButtonElement).disabled = false;
        (document.getElementById('btn-npm') as HTMLButtonElement).disabled = false;
        document.getElementById('stat-status')!.innerHTML = '<span class="badge bg-secondary">Idle</span>';
        toast('Sync failed to start', 'error');
    });
}

// Reconcile button on the Docker tab
document.getElementById('btn-reconcile')!.addEventListener('click', runReconcile);
