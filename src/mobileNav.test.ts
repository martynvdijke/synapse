import { describe, it, expect, beforeEach, afterEach } from 'vitest';
import { initMobileNav, openMobileNav, closeMobileNav, isMobileNavOpen, syncMobileNavForTarget } from './mobileNav';
import { applyTabVisibility } from './tabVisibility';

function buildDom(): void {
    document.body.innerHTML = `
        <nav class="navbar app-navbar">
            <button type="button" id="btn-mobile-menu" aria-controls="mobile-nav-drawer" aria-expanded="false" aria-label="Open navigation menu"></button>
        </nav>
        <div id="main-content"></div>
        <div class="mobile-tab-bar" id="mobile-tab-bar">
            <button type="button" id="btn-mobile-tabs" aria-controls="mobile-nav-drawer" aria-expanded="false" aria-label="Current tab: Docker Compose. Open navigation menu.">
                <svg><use id="mobile-tab-icon-use" href="#i-box"></use></svg>
                <span id="mobile-tab-current-label">Docker Compose</span>
            </button>
        </div>
        <ul class="nav nav-tabs">
            <li><button class="nav-link active" id="tab-btn-docker" role="tab" data-bs-toggle="tab" data-bs-target="#tab-docker">Docker Compose</button></li>
            <li><button class="nav-link" id="tab-btn-kuma" role="tab" data-bs-toggle="tab" data-bs-target="#tab-kuma"><svg><use href="#i-activity"></use></svg>Uptime Kuma</button></li>
        </ul>
        <div id="tab-docker" class="tab-pane show active"></div>
        <div id="tab-kuma" class="tab-pane"></div>
        <div id="mobile-nav-backdrop" aria-hidden="true"></div>
        <aside id="mobile-nav-drawer" role="dialog" aria-modal="true" aria-hidden="true" tabindex="-1" inert>
            <div class="mobile-nav-head">
                <button type="button" id="btn-mobile-nav-close" aria-label="Close navigation menu">x</button>
            </div>
            <button type="button" id="drawer-tab-docker" data-drawer-tab="docker" class="is-active" aria-current="page">Docker Compose</button>
            <button type="button" id="drawer-tab-kuma" data-drawer-tab="kuma">Uptime Kuma</button>
            <button type="button" id="drawer-btn-refresh" data-drawer-action="refresh">Refresh data</button>
            <button type="button" id="drawer-btn-eink" data-drawer-action="eink">E-ink mode</button>
            <button type="button" id="drawer-btn-notifications" data-drawer-action="notifications">Notifications</button>
            <button type="button" id="drawer-btn-logout" data-drawer-action="logout">Log out</button>
        </aside>
        <button type="button" id="btn-global-refresh">refresh</button>
        <button type="button" id="btn-eink">E-ink: Off</button>
        <button type="button" id="btn-notifications">bell</button>
        <button type="button" id="btn-logout">logout</button>
    `;
    initMobileNav();
}

describe('mobileNav', () => {
    beforeEach(() => {
        try { localStorage.removeItem('synapse_hidden_tabs'); } catch { /* ignore */ }
        document.documentElement.classList.remove('mobile-nav-open');
        buildDom();
    });

    afterEach(() => {
        closeMobileNav(false);
    });

    it('syncs active drawer item and sticky bar label/icon', () => {
        syncMobileNavForTarget('#tab-kuma');
        const kuma = document.getElementById('drawer-tab-kuma')!;
        const docker = document.getElementById('drawer-tab-docker')!;
        expect(kuma.classList.contains('is-active')).toBe(true);
        expect(kuma.getAttribute('aria-current')).toBe('page');
        expect(docker.classList.contains('is-active')).toBe(false);
        expect(docker.hasAttribute('aria-current')).toBe(false);
        expect(document.getElementById('mobile-tab-current-label')!.textContent).toBe('Uptime Kuma');
        expect(document.getElementById('mobile-tab-icon-use')!.getAttribute('href')).toBe('#i-activity');
        expect(document.getElementById('btn-mobile-tabs')!.getAttribute('aria-label')).toContain('Uptime Kuma');
    });

    it('opens and closes with aria state, background inert and focus return', () => {
        const trigger = document.getElementById('btn-mobile-menu') as HTMLButtonElement;
        const drawer = document.getElementById('mobile-nav-drawer')!;
        const main = document.getElementById('main-content')!;
        trigger.focus();
        trigger.click();

        expect(isMobileNavOpen()).toBe(true);
        expect(drawer.classList.contains('is-open')).toBe(true);
        expect(drawer.getAttribute('aria-hidden')).toBe('false');
        expect(drawer.hasAttribute('inert')).toBe(false);
        expect(trigger.getAttribute('aria-expanded')).toBe('true');
        expect(document.getElementById('btn-mobile-tabs')!.getAttribute('aria-expanded')).toBe('true');
        expect(document.documentElement.classList.contains('mobile-nav-open')).toBe(true);
        expect(main.hasAttribute('inert')).toBe(true);
        expect(document.getElementById('mobile-nav-backdrop')!.classList.contains('is-open')).toBe(true);
        expect(document.activeElement).toBe(drawer);

        document.getElementById('btn-mobile-nav-close')!.click();
        expect(isMobileNavOpen()).toBe(false);
        expect(drawer.hasAttribute('inert')).toBe(true);
        expect(drawer.getAttribute('aria-hidden')).toBe('true');
        expect(trigger.getAttribute('aria-expanded')).toBe('false');
        expect(main.hasAttribute('inert')).toBe(false);
        expect(document.documentElement.classList.contains('mobile-nav-open')).toBe(false);
        expect(document.activeElement).toBe(trigger);
    });

    it('closes on Escape and on backdrop click', () => {
        const trigger = document.getElementById('btn-mobile-menu') as HTMLButtonElement;
        trigger.focus();
        trigger.click();
        document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
        expect(isMobileNavOpen()).toBe(false);
        expect(document.activeElement).toBe(trigger);

        trigger.click();
        document.getElementById('mobile-nav-backdrop')!.click();
        expect(isMobileNavOpen()).toBe(false);
    });

    it('traps Tab focus inside the drawer while open', () => {
        const drawer = document.getElementById('mobile-nav-drawer')!;
        openMobileNav();
        const logout = document.getElementById('drawer-btn-logout') as HTMLButtonElement;
        const closeBtn = document.getElementById('btn-mobile-nav-close') as HTMLButtonElement;
        logout.focus();
        document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Tab', bubbles: true }));
        expect(document.activeElement).toBe(closeBtn);

        closeBtn.focus();
        drawer.focus();
        document.dispatchEvent(new KeyboardEvent('keydown', { key: 'Tab', shiftKey: true, bubbles: true }));
        expect(document.activeElement).toBe(logout);
    });

    it('delegates drawer tab selection to the real Bootstrap tab button', () => {
        let clicked = 0;
        document.getElementById('tab-btn-kuma')!.addEventListener('click', () => { clicked++; });
        openMobileNav();
        document.getElementById('drawer-tab-kuma')!.click();
        expect(clicked).toBe(1);
        expect(isMobileNavOpen()).toBe(false);
    });

    it('delegates drawer actions to the navbar controls', () => {
        const clicks: string[] = [];
        (['btn-global-refresh', 'btn-eink', 'btn-notifications', 'btn-logout'] as const).forEach((id) => {
            document.getElementById(id)!.addEventListener('click', () => { clicks.push(id); });
        });

        const actions: Array<[string, string]> = [
            ['drawer-btn-refresh', 'btn-global-refresh'],
            ['drawer-btn-eink', 'btn-eink'],
            ['drawer-btn-notifications', 'btn-notifications'],
            ['drawer-btn-logout', 'btn-logout'],
        ];
        actions.forEach(([drawerId, expected]) => {
            openMobileNav();
            document.getElementById(drawerId)!.click();
            expect(clicks[clicks.length - 1]).toBe(expected);
            expect(isMobileNavOpen()).toBe(false);
        });
    });

    it('reflects hidden tabs from tab visibility settings', () => {
        try { localStorage.setItem('synapse_hidden_tabs', JSON.stringify(['kuma'])); } catch { /* ignore */ }
        applyTabVisibility();
        const drawerKuma = document.getElementById('drawer-tab-kuma')!;
        expect(drawerKuma.classList.contains('d-none')).toBe(true);
        expect(drawerKuma.hasAttribute('hidden')).toBe(true);

        try { localStorage.removeItem('synapse_hidden_tabs'); } catch { /* ignore */ }
        applyTabVisibility();
        expect(drawerKuma.classList.contains('d-none')).toBe(false);
        expect(drawerKuma.hasAttribute('hidden')).toBe(false);
    });
});
