// Quick filter for dashboard tables (Docker, Kuma, NPM, History, Events).
// Rows are hidden with a CSS class so rendering code stays untouched and the
// underlying row data / IDs are never rewritten. Detail rows follow their
// parent row when a query is active.

interface FilterConfig {
    key: string;
    tbodyId: string;
    rowSelector: string;
    detailSelector?: string;
}

const TABLES: FilterConfig[] = [
    { key: 'docker', tbodyId: 'docker-tbody', rowSelector: 'tr.docker-service-row', detailSelector: 'tr.docker-detail-row' },
    { key: 'kuma', tbodyId: 'kuma-tbody', rowSelector: 'tr[data-action="show-monitor-stats"]' },
    { key: 'npm', tbodyId: 'npm-tbody', rowSelector: 'tr.npm-proxy-row', detailSelector: 'tr.npm-detail-row' },
    { key: 'history', tbodyId: 'history-tbody', rowSelector: 'tr' },
    { key: 'events', tbodyId: 'events-tbody', rowSelector: 'tr' },
];

function inputFor(key: string): HTMLInputElement | null {
    return document.querySelector('[data-table-filter="' + key + '"]') as HTMLInputElement | null;
}

export function applyTableFilter(key: string): void {
    var cfg = TABLES.filter(function(t) { return t.key === key; })[0];
    if (!cfg) return;
    var input = inputFor(key);
    var tbody = document.getElementById(cfg.tbodyId);
    if (!input || !tbody) return;

    var q = input.value.trim().toLowerCase();
    var allRows = Array.from(tbody.children).filter(function(el) { return el.tagName === 'TR'; }) as HTMLElement[];
    var rows = allRows.filter(function(tr) {
        if (tr.classList.contains('skeleton-row')) return false;
        if (tr.querySelector('.empty-state')) return false;
        if (cfg.detailSelector && tr.matches(cfg.detailSelector)) return false;
        if (cfg.rowSelector !== 'tr' && !tr.matches(cfg.rowSelector)) return false;
        if (cfg.rowSelector === 'tr' && !tr.querySelector('td[data-label]')) return false;
        return true;
    });

    var visible = 0;
    var hiddenByIdx: Record<string, boolean> = {};
    rows.forEach(function(tr) {
        var text = (tr.textContent || '').toLowerCase();
        var match = !q || text.indexOf(q) !== -1;
        tr.classList.toggle('filter-hidden', !match);
        if (match) visible++;
        var idx = tr.getAttribute('data-idx');
        if (idx !== null) hiddenByIdx[idx] = !match;
    });

    if (cfg.detailSelector) {
        var details = Array.from(tbody.querySelectorAll(cfg.detailSelector)) as HTMLElement[];
        details.forEach(function(d) {
            var idx = d.getAttribute('data-idx');
            var hide = q !== '' && idx !== null && !!hiddenByIdx[idx];
            d.classList.toggle('filter-hidden', hide);
        });
    }

    var total = rows.length;
    var countEl = document.querySelector('[data-filter-count="' + key + '"]');
    if (countEl) {
        if (total === 0) countEl.textContent = '\u2014';
        else if (q) countEl.textContent = visible + ' of ' + total;
        else countEl.textContent = String(total);
    }
    var emptyEl = document.querySelector('[data-filter-empty="' + key + '"]');
    if (emptyEl) emptyEl.classList.toggle('d-none', !(q !== '' && total > 0 && visible === 0));
    var clearBtn = document.querySelector('[data-filter-clear="' + key + '"]');
    if (clearBtn) clearBtn.classList.toggle('d-none', q === '');
}

function observeTable(cfg: FilterConfig): void {
    var tbody = document.getElementById(cfg.tbodyId);
    if (!tbody || typeof MutationObserver === 'undefined') return;
    var observer = new MutationObserver(function() {
        applyTableFilter(cfg.key); // keeps rows and counts in sync after list reloads
    });
    observer.observe(tbody, { childList: true });
}

export function initTableFilters(): void {
    TABLES.forEach(function(cfg) {
        var input = inputFor(cfg.key);
        if (!input) return;
        const inputEl = input;
        inputEl.addEventListener('input', function() { applyTableFilter(cfg.key); });
        inputEl.addEventListener('keydown', function(e) {
            if (e.key === 'Escape' && inputEl.value !== '') {
                inputEl.value = '';
                applyTableFilter(cfg.key);
            }
        });
        var clearBtn = document.querySelector('[data-filter-clear="' + cfg.key + '"]');
        if (clearBtn) {
            clearBtn.addEventListener('click', function() {
                inputEl.value = '';
                applyTableFilter(cfg.key);
                inputEl.focus();
            });
        }
        observeTable(cfg);
        applyTableFilter(cfg.key);
    });

    // "/" focuses the quick filter of the visible tab, Escape leaves it.
    document.addEventListener('keydown', function(e) {
        if (e.key !== '/' || e.ctrlKey || e.metaKey || e.altKey) return;
        var target = e.target as HTMLElement | null;
        if (target && (target.tagName === 'INPUT' || target.tagName === 'TEXTAREA' || target.tagName === 'SELECT' || target.isContentEditable)) return;
        var activePane = document.querySelector('.tab-pane.show.active');
        if (!activePane) return;
        var filter = activePane.querySelector('[data-table-filter]') as HTMLInputElement | null;
        if (!filter) return;
        e.preventDefault();
        filter.focus();
        filter.select();
    });
}
