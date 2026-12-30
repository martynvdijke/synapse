// Mobile navigation drawer + sticky current-tab bar.
// Keeps the existing Bootstrap tab buttons as the single source of truth:
// drawer entries mirror and trigger them, never duplicate their IDs.

var initializedDrawer: HTMLElement | null = null;
var lastFocused: HTMLElement | null = null;
var inertSiblings: HTMLElement[] = [];

function getDrawer(): HTMLElement | null {
    return document.getElementById('mobile-nav-drawer');
}

function getBackdrop(): HTMLElement | null {
    return document.getElementById('mobile-nav-backdrop');
}

export function isMobileNavOpen(): boolean {
    var drawer = getDrawer();
    return !!drawer && drawer.classList.contains('is-open');
}

function lockBackground(drawer: HTMLElement): void {
    inertSiblings = [];
    Array.prototype.forEach.call(document.body.children, function(el: Element) {
        if (el === drawer) return;
        if (el.id === 'mobile-nav-backdrop') return;
        var tag = el.tagName;
        if (tag === 'SCRIPT' || tag === 'STYLE' || tag === 'LINK') return;
        if (el.hasAttribute('inert')) return;
        el.setAttribute('inert', '');
        inertSiblings.push(el as HTMLElement);
    });
}

function unlockBackground(): void {
    inertSiblings.forEach(function(el) {
        el.removeAttribute('inert');
    });
    inertSiblings = [];
}

function getFocusable(container: HTMLElement): HTMLElement[] {
    var nodes = container.querySelectorAll<HTMLElement>(
        'a[href], button:not([disabled]), input:not([disabled]), select:not([disabled]), ' +
        'textarea:not([disabled]), [tabindex]:not([tabindex="-1"])'
    );
    return Array.prototype.filter.call(nodes, function(el: HTMLElement) {
        if (el.hasAttribute('hidden')) return false;
        if (el.classList.contains('d-none')) return false;
        if (el.getAttribute('aria-hidden') === 'true') return false;
        return true;
    }) as HTMLElement[];
}

function handleKeydown(e: KeyboardEvent): void {
    var drawer = getDrawer();
    if (!drawer || !drawer.classList.contains('is-open')) return;

    if (e.key === 'Escape') {
        e.preventDefault();
        closeMobileNav(true);
        return;
    }
    if (e.key !== 'Tab') return;

    var focusable = getFocusable(drawer);
    if (!focusable.length) {
        e.preventDefault();
        drawer.focus({ preventScroll: true });
        return;
    }

    var active = document.activeElement as HTMLElement | null;
    var first = focusable[0];
    var last = focusable[focusable.length - 1];

    if (!active || active === drawer || !drawer.contains(active)) {
        e.preventDefault();
        (e.shiftKey ? last : first).focus();
        return;
    }
    if (e.shiftKey && active === first) {
        e.preventDefault();
        last.focus();
    } else if (!e.shiftKey && active === last) {
        e.preventDefault();
        first.focus();
    }
}

export function openMobileNav(): void {
    var drawer = getDrawer();
    if (!drawer || drawer.classList.contains('is-open')) return;

    var active = document.activeElement;
    lastFocused = active && active instanceof HTMLElement ? active : null;

    lockBackground(drawer);
    drawer.removeAttribute('inert');
    drawer.setAttribute('aria-hidden', 'false');
    drawer.classList.add('is-open');

    var backdrop = getBackdrop();
    if (backdrop) backdrop.classList.add('is-open');

    document.querySelectorAll<HTMLElement>('[aria-controls="mobile-nav-drawer"]').forEach(function(trigger) {
        trigger.setAttribute('aria-expanded', 'true');
    });
    document.documentElement.classList.add('mobile-nav-open');
    document.addEventListener('keydown', handleKeydown);
    drawer.focus({ preventScroll: true });
}

export function closeMobileNav(restoreFocus: boolean = true): void {
    var drawer = getDrawer();
    if (!drawer) return;

    var wasOpen = drawer.classList.contains('is-open');
    drawer.classList.remove('is-open');
    drawer.setAttribute('aria-hidden', 'true');
    drawer.setAttribute('inert', '');

    var backdrop = getBackdrop();
    if (backdrop) backdrop.classList.remove('is-open');

    document.querySelectorAll<HTMLElement>('[aria-controls="mobile-nav-drawer"]').forEach(function(trigger) {
        trigger.setAttribute('aria-expanded', 'false');
    });
    document.documentElement.classList.remove('mobile-nav-open');
    document.removeEventListener('keydown', handleKeydown);
    unlockBackground();

    var target = lastFocused;
    lastFocused = null;
    if (restoreFocus && wasOpen && target && document.contains(target)) {
        target.focus({ preventScroll: true });
    }
}

// Reflect the active Bootstrap tab in the drawer and the sticky mobile bar.
export function syncMobileNavForTarget(target: string): void {
    var tabId = target.indexOf('#tab-') === 0 ? target.slice(5) : '';
    if (!tabId) return;

    document.querySelectorAll<HTMLElement>('[data-drawer-tab]').forEach(function(item) {
        var active = item.getAttribute('data-drawer-tab') === tabId;
        item.classList.toggle('is-active', active);
        if (active) item.setAttribute('aria-current', 'page');
        else item.removeAttribute('aria-current');
    });

    var btn = document.getElementById('tab-btn-' + tabId);
    if (!btn) return;

    var label = (btn.textContent || '').trim();
    var labelEl = document.getElementById('mobile-tab-current-label');
    if (labelEl) labelEl.textContent = label;

    var useEl = document.getElementById('mobile-tab-icon-use');
    var sourceUse = btn.querySelector('svg use');
    if (useEl && sourceUse) {
        var href = sourceUse.getAttribute('href') || sourceUse.getAttribute('xlink:href');
        if (href) useEl.setAttribute('href', href);
    }

    var barBtn = document.getElementById('btn-mobile-tabs');
    if (barBtn) barBtn.setAttribute('aria-label', 'Current tab: ' + label + '. Open navigation menu.');
}

function selectDrawerTab(item: HTMLElement): void {
    var tabId = item.getAttribute('data-drawer-tab') || '';
    var btn = document.getElementById('tab-btn-' + tabId);
    if (!btn) {
        closeMobileNav(true);
        return;
    }

    var alreadyActive = btn.classList.contains('active');
    closeMobileNav(false);
    if (alreadyActive) {
        var pane = document.getElementById('tab-' + tabId);
        if (pane) {
            pane.setAttribute('tabindex', '-1');
            pane.focus({ preventScroll: true });
        }
        return;
    }
    btn.click();
}

function runDrawerAction(action: string): void {
    switch (action) {
        case 'notifications': {
            closeMobileNav(false);
            var bell = document.getElementById('btn-notifications');
            if (bell) bell.click();
            break;
        }
        case 'refresh': {
            closeMobileNav(true);
            var refreshBtn = document.getElementById('btn-global-refresh');
            if (refreshBtn) refreshBtn.click();
            break;
        }
        case 'eink': {
            closeMobileNav(true);
            var einkBtn = document.getElementById('btn-eink');
            if (einkBtn) einkBtn.click();
            break;
        }
        case 'logout': {
            closeMobileNav(false);
            var logoutBtn = document.getElementById('btn-logout');
            if (logoutBtn) logoutBtn.click();
            break;
        }
        default:
            break;
    }
}

function bindOnce(el: HTMLElement, flag: string, handler: EventListener): void {
    if (el.dataset[flag] === 'true') return;
    el.dataset[flag] = 'true';
    el.addEventListener('click', handler);
}

export function initMobileNav(): void {
    var drawer = getDrawer();
    if (!drawer || initializedDrawer === drawer) return;
    initializedDrawer = drawer;

    drawer.classList.remove('is-open');
    drawer.setAttribute('aria-hidden', 'true');
    drawer.setAttribute('inert', '');
    var backdrop = getBackdrop();
    if (backdrop) backdrop.classList.remove('is-open');

    document.querySelectorAll<HTMLElement>('[aria-controls="mobile-nav-drawer"]').forEach(function(trigger) {
        bindOnce(trigger, 'mobileNavBound', function() {
            if (isMobileNavOpen()) closeMobileNav(true);
            else openMobileNav();
        });
    });

    var closeBtn = document.getElementById('btn-mobile-nav-close');
    if (closeBtn) bindOnce(closeBtn, 'mobileNavBound', function() { closeMobileNav(true); });

    if (backdrop) bindOnce(backdrop, 'mobileNavBound', function() { closeMobileNav(true); });

    document.querySelectorAll<HTMLElement>('[data-drawer-tab]').forEach(function(item) {
        bindOnce(item, 'mobileNavBound', function() { selectDrawerTab(item); });
    });

    document.querySelectorAll<HTMLElement>('[data-drawer-action]').forEach(function(item) {
        bindOnce(item, 'mobileNavBound', function() {
            runDrawerAction(item.getAttribute('data-drawer-action') || '');
        });
    });

    document.querySelectorAll<HTMLElement>('[data-bs-toggle="tab"]').forEach(function(btn) {
        if (btn.dataset.mobileNavTabBound === 'true') return;
        btn.dataset.mobileNavTabBound = 'true';
        btn.addEventListener('shown.bs.tab', function(e: Event) {
            var target = (e.target as HTMLElement).getAttribute('data-bs-target');
            if (target) syncMobileNavForTarget(target);
        });
    });

    window.addEventListener('resize', function() {
        if (window.innerWidth >= 992 && isMobileNavOpen()) closeMobileNav(false);
    });

    var active = document.querySelector('.nav-tabs .nav-link.active') as HTMLElement | null;
    var target = active ? active.getAttribute('data-bs-target') : null;
    if (target) syncMobileNavForTarget(target);
}
