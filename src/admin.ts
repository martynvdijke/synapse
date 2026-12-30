// Settings tab: admin-only user and invite-code management.
import type { AdminUser, AutheliaInstanceJSON, InviteCode, MeResponse } from './types';
import { apiFetch, copyText, esc } from './api';
import { toast } from './toast';
import { showConfirmModal } from './modal';

let initialized = false;
let currentUserID = 0;
let invitesCache: InviteCode[] = [];
let lastCreatedInvite: InviteCode | null = null;
let inviteInstanceDefaultApplied = false;

function inputValue(id: string): string {
    var el = document.getElementById(id) as HTMLInputElement | null;
    return el ? el.value.trim() : '';
}

function splitGroups(raw: string): string[] {
    return raw.split(',').map(function(g) { return g.trim(); }).filter(function(g) { return g.length > 0; });
}

function instanceSelectValue(id: string): number {
    var el = document.getElementById(id) as HTMLSelectElement | null;
    if (!el) return 0;
    var n = parseInt(el.value || '0', 10);
    return isNaN(n) ? 0 : n;
}

function populateInstanceSelects(instances: AutheliaInstanceJSON[]): void {
    ['admin-user-authelia-instance', 'invite-authelia-instance'].forEach(function(id) {
        var sel = document.getElementById(id) as HTMLSelectElement | null;
        if (!sel) return;
        var prev = sel.value || '0';
        var label = id === 'admin-user-authelia-instance'
            ? 'Local Synapse account only'
            : 'None (local Synapse account only)';
        var html = '<option value="0">' + esc(label) + '</option>';
        (instances || []).forEach(function(inst) {
            html += '<option value="' + inst.id + '">' + esc(inst.name) + ' (' + esc(inst.config_path) + ')</option>';
        });
        sel.innerHTML = html;
        if (prev && Array.prototype.some.call(sel.options, function(o: HTMLOptionElement) { return o.value === prev; })) {
            sel.value = prev;
        }
        if (id === 'invite-authelia-instance' && !inviteInstanceDefaultApplied && (instances || []).length > 0 && (!prev || prev === '0')) {
            sel.value = String(instances[0].id);
            inviteInstanceDefaultApplied = true;
        }
    });
}

function inviteLink(code: string): string {
    return window.location.origin + '/register?code=' + encodeURIComponent(code);
}

function formatDate(value?: string | null): string {
    if (!value) return '—';
    var d = new Date(value);
    return isNaN(d.getTime()) ? '—' : d.toLocaleString();
}

function renderUsers(users: AdminUser[]): void {
    var el = document.getElementById('admin-users-list');
    if (!el) return;
    if (!users || !users.length) {
        el.innerHTML = '<span class="text-muted">No local users found.</span>';
        return;
    }
    var html = '<div class="table-responsive"><table class="table table-sm align-middle mb-0">'
        + '<thead class="table-light"><tr><th>Username</th><th>Email</th><th>Role</th><th class="text-end">Action</th></tr></thead><tbody>';
    users.forEach(function(u) {
        var role = u.is_admin ? '<span class="badge bg-danger">Admin</span>' : '<span class="badge bg-secondary">User</span>';
        var self = u.id === currentUserID;
        var emailCell = u.email ? esc(u.email) : '—';
        if (u.email) {
            emailCell += u.email_verified
                ? ' <span class="badge bg-success ms-1">Verified</span>'
                : ' <span class="badge bg-warning ms-1">Unverified</span>';
        }
        html += '<tr>'
            + '<td><code>' + esc(u.username) + '</code>' + (self ? ' <span class="text-muted">(you)</span>' : '') + '</td>'
            + '<td class="text-muted small">' + emailCell + '</td>'
            + '<td>' + role + '</td>'
            + '<td class="text-end">'
            + (self ? '<span class="text-muted small">—</span>'
                : '<button type="button" class="btn btn-outline-danger btn-sm" data-admin-action="delete-user" data-id="' + u.id + '" data-name="' + esc(u.username) + '">Delete</button>')
            + '</td></tr>';
    });
    html += '</tbody></table></div>';
    el.innerHTML = html;
}

function renderInvites(invites: InviteCode[]): void {
    var el = document.getElementById('admin-invites-list');
    if (!el) return;
    invitesCache = invites || [];
    if (!invitesCache.length) {
        el.innerHTML = '<span class="text-muted">No invite codes generated yet.</span>';
        return;
    }
    var html = '<div class="table-responsive"><table class="table table-sm align-middle mb-0">'
        + '<thead class="table-light"><tr><th>Code</th><th>Note</th><th>Recipient email</th><th>Status</th><th>Expires</th><th class="text-end">Action</th></tr></thead><tbody>';
    invitesCache.forEach(function(inv) {
        var badge = inv.status === 'active' ? 'bg-success'
            : inv.status === 'used' ? 'bg-primary'
            : inv.status === 'revoked' ? 'bg-danger' : 'bg-secondary';
        var emailCell = '<span class="text-muted">—</span>';
        if (inv.recipient_email) {
            var sent = !!inv.email_sent_at;
            emailCell = '<div class="small">' + esc(inv.recipient_email) + '</div>'
                + '<div class="mt-1"><span class="badge ' + (sent ? 'bg-success' : 'bg-warning') + '"'
                + (sent && inv.email_sent_at ? ' title="Sent ' + esc(formatDate(inv.email_sent_at)) + '"' : '')
                + '>' + (sent ? 'Sent' : 'Not sent') + '</span></div>';
        }
        var actions = '<div class="d-inline-flex flex-wrap gap-1 justify-content-end">';
        if (inv.status === 'active' && inv.recipient_email) {
            actions += '<button type="button" class="btn btn-outline-primary btn-sm" data-admin-action="send-invite-email" data-id="' + inv.id + '">'
                + (inv.email_sent_at ? 'Resend email' : 'Send email') + '</button>';
        }
        actions += '<button type="button" class="btn btn-outline-secondary btn-sm" data-admin-action="copy-invite" data-id="' + inv.id + '">Copy link</button>';
        if (inv.status === 'active') {
            actions += '<button type="button" class="btn btn-outline-danger btn-sm" data-admin-action="revoke-invite" data-id="' + inv.id + '">Revoke</button>';
        }
        actions += '</div>';
        html += '<tr>'
            + '<td><code class="small">' + esc(inv.code) + '</code></td>'
            + '<td class="small">' + (inv.note ? esc(inv.note) : '<span class="text-muted">—</span>') + '</td>'
            + '<td class="small">' + emailCell + '</td>'
            + '<td><span class="badge ' + badge + '">' + esc(inv.status) + '</span></td>'
            + '<td class="small">' + (inv.expires_at ? esc(formatDate(inv.expires_at)) : '<span class="text-muted">Never</span>') + '</td>'
            + '<td class="text-end">' + actions + '</td>'
            + '</tr>';
    });
    html += '</tbody></table></div>';
    el.innerHTML = html;
}

function showCreatedInvite(inv: InviteCode): void {
    lastCreatedInvite = inv;
    var box = document.getElementById('invite-created');
    if (!box) return;
    var link = inviteLink(inv.code);
    var failed = !!inv.recipient_email && !inv.email_sent;
    box.classList.remove('alert-success', 'alert-warning', 'd-none');
    box.classList.add(failed ? 'alert-warning' : 'alert-success');
    var emailStatus = '';
    if (inv.recipient_email) {
        if (inv.email_sent) {
            emailStatus = '<div class="small mt-1">Invite email sent to <strong>' + esc(inv.recipient_email) + '</strong>.</div>';
        } else {
            emailStatus = '<div class="small mt-1">Invite created, but the email to <strong>' + esc(inv.recipient_email) + '</strong> could not be sent'
                + (inv.email_error ? ': ' + esc(inv.email_error) : '')
                + '. Copy the link below or use <em>Send email</em> in the list to try again.</div>';
        }
    }
    box.innerHTML = '<div class="d-flex flex-wrap align-items-center gap-2">'
        + '<span><strong>Invite created</strong>' + (inv.expires_at ? ' · expires ' + esc(formatDate(inv.expires_at)) : ' · never expires') + '</span>'
        + '<code class="user-select-all">' + esc(inv.code) + '</code>'
        + '<input class="form-control form-control-sm flex-grow-1" style="min-width:220px" readonly value="' + esc(link) + '" aria-label="Invite registration link">'
        + '<button type="button" class="btn btn-outline-secondary btn-sm" id="btn-copy-created-invite">Copy link</button>'
        + '</div>' + emailStatus;
    box.classList.remove('d-none');
    var btn = document.getElementById('btn-copy-created-invite');
    if (btn) {
        btn.addEventListener('click', function() {
            if (!lastCreatedInvite) return;
            copyText(inviteLink(lastCreatedInvite.code)).then(function() { toast('Invite link copied', 'success'); });
        });
    }
}

function loadUsers(): void {
    var el = document.getElementById('admin-users-list');
    apiFetch('/api/users')
        .then(function(r) { return r.json() as Promise<AdminUser[] & { error?: string }>; })
        .then(function(users) {
            if (!Array.isArray(users)) {
                if (el) el.innerHTML = '<span class="text-danger">' + esc((users && (users as unknown as { error?: string }).error) || 'Could not load users') + '</span>';
                return;
            }
            renderUsers(users);
        })
        .catch(function() { if (el) el.innerHTML = '<span class="text-danger">Could not load users.</span>'; });
}

function loadInvites(): void {
    var el = document.getElementById('admin-invites-list');
    apiFetch('/api/invites')
        .then(function(r) { return r.json() as Promise<InviteCode[] & { error?: string }>; })
        .then(function(invites) {
            if (!Array.isArray(invites)) {
                if (el) el.innerHTML = '<span class="text-danger">' + esc((invites && (invites as unknown as { error?: string }).error) || 'Could not load invites') + '</span>';
                return;
            }
            renderInvites(invites);
        })
        .catch(function() { if (el) el.innerHTML = '<span class="text-danger">Could not load invite codes.</span>'; });
}

export function loadAdminSettings(): void {
    var only = document.getElementById('admin-only-section');
    var note = document.getElementById('admin-access-note');
    apiFetch('/api/auth/me')
        .then(function(r) { return r.json() as Promise<MeResponse>; })
        .then(function(me) {
            currentUserID = me.id || 0;
            if (!me.is_admin) {
                if (only) only.classList.add('d-none');
                if (note) note.classList.remove('d-none');
                return;
            }
            if (note) note.classList.add('d-none');
            if (only) only.classList.remove('d-none');
            apiFetch('/api/authelia-instances')
                .then(function(r) { return r.json() as Promise<AutheliaInstanceJSON[]>; })
                .then(function(instances) { populateInstanceSelects(Array.isArray(instances) ? instances : []); })
                .catch(function() { populateInstanceSelects([]); });
            loadUsers();
            loadInvites();
        })
        .catch(function() {
            if (only) only.classList.add('d-none');
            if (note) {
                note.textContent = 'Could not determine your access level. Reload the page and sign in again.';
                note.classList.remove('d-none');
            }
        });
}

function createUser(): void {
    var username = inputValue('admin-user-username');
    var password = inputValue('admin-user-password');
    var email = inputValue('admin-user-email');
    if (!username) { toast('Username is required', 'error'); return; }
    if (password.length < 8) { toast('Password must be at least 8 characters', 'error'); return; }
    var isAdminEl = document.getElementById('admin-user-is-admin') as HTMLInputElement | null;
    var btn = document.getElementById('btn-admin-user-create') as HTMLButtonElement | null;
    if (btn) btn.disabled = true;
    apiFetch('/api/users', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
            username: username,
            password: password,
            email: email,
            is_admin: !!(isAdminEl && isAdminEl.checked),
            authelia_instance_id: instanceSelectValue('admin-user-authelia-instance'),
            authelia_groups: splitGroups(inputValue('admin-user-authelia-groups')),
        }),
    })
        .then(function(r) { return r.json() as Promise<{ error?: string }>; })
        .then(function(d) {
            if (d.error) { toast(d.error, 'error'); return; }
            toast('User created', 'success');
            ['admin-user-username', 'admin-user-email', 'admin-user-password', 'admin-user-authelia-groups'].forEach(function(id) {
                var el = document.getElementById(id) as HTMLInputElement | null;
                if (el) el.value = '';
            });
            if (isAdminEl) isAdminEl.checked = false;
            loadUsers();
        })
        .catch(function(err: unknown) { if (err instanceof Error && err.message === 'not authenticated') return; toast('Failed to create user', 'error'); })
        .finally(function() { if (btn) btn.disabled = false; });
}

function createInvite(): void {
    var expiresInput = inputValue('invite-expires-at');
    var expiresAt = '';
    if (expiresInput) {
        var d = new Date(expiresInput);
        if (isNaN(d.getTime())) { toast('Invalid expiry date', 'error'); return; }
        expiresAt = d.toISOString();
    }
    var btn = document.getElementById('btn-admin-invite-create') as HTMLButtonElement | null;
    if (btn) btn.disabled = true;
    var email = inputValue('invite-email');
    apiFetch('/api/invites', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
            note: inputValue('invite-note'),
            email: email || undefined,
            expires_at: expiresAt,
            authelia_instance_id: instanceSelectValue('invite-authelia-instance'),
            authelia_groups: splitGroups(inputValue('invite-groups')),
        }),
    })
        .then(function(r) { return r.json() as Promise<InviteCode & { error?: string }>; })
        .then(function(inv) {
            if (inv.error) { toast(inv.error, 'error'); return; }
            toast('Invite created', 'success');
            showCreatedInvite(inv);
            ['invite-note', 'invite-email', 'invite-groups', 'invite-expires-at'].forEach(function(id) {
                var el = document.getElementById(id) as HTMLInputElement | null;
                if (el) el.value = '';
            });
            loadInvites();
        })
        .catch(function(err: unknown) { if (err instanceof Error && err.message === 'not authenticated') return; toast('Failed to create invite', 'error'); })
        .finally(function() { if (btn) btn.disabled = false; });
}

function deleteUser(id: number, name: string): void {
    showConfirmModal('Delete user "' + name + '"? Their local account will be removed.', 'Delete User').then(function(ok) {
        if (!ok) return;
        apiFetch('/api/users/' + id, { method: 'DELETE' })
            .then(function(r) { return r.json() as Promise<{ error?: string }>; })
            .then(function(d) {
                if (d.error) { toast(d.error, 'error'); return; }
                toast('User deleted', 'success');
                loadUsers();
            })
            .catch(function(err: unknown) { if (err instanceof Error && err.message === 'not authenticated') return; toast('Failed to delete user', 'error'); });
    });
}

function revokeInvite(id: number): void {
    showConfirmModal('Revoke this invite code? The registration link will stop working.', 'Revoke Invite').then(function(ok) {
        if (!ok) return;
        apiFetch('/api/invites/' + id + '/revoke', { method: 'POST' })
            .then(function(r) { return r.json() as Promise<{ error?: string }>; })
            .then(function(d) {
                if (d.error) { toast(d.error, 'error'); return; }
                toast('Invite revoked', 'success');
                loadInvites();
            })
            .catch(function(err: unknown) { if (err instanceof Error && err.message === 'not authenticated') return; toast('Failed to revoke invite', 'error'); });
    });
}

function sendInviteEmail(id: number, btn?: HTMLButtonElement | null): void {
    if (btn) btn.disabled = true;
    apiFetch('/api/invites/' + id + '/send-email', { method: 'POST' })
        .then(function(r) {
            return r.json().then(function(d) { return { ok: r.ok, d: d as InviteCode & { error?: string } }; });
        })
        .then(function(res) {
            if (!res.ok || (res.d && res.d.error)) {
                toast((res.d && res.d.error) || 'Could not send invite email', 'error');
                return;
            }
            var to = res.d && res.d.recipient_email ? ' to ' + res.d.recipient_email : '';
            toast('Invite email sent' + to, 'success');
            loadInvites();
        })
        .catch(function(err: unknown) {
            if (err instanceof Error && err.message === 'not authenticated') return;
            toast('Failed to send invite email', 'error');
        })
        .finally(function() { if (btn) btn.disabled = false; });
}

export function initAdminSettings(): void {
    if (initialized) return;
    initialized = true;
    var createUserBtn = document.getElementById('btn-admin-user-create');
    if (createUserBtn) createUserBtn.addEventListener('click', createUser);
    var createInviteBtn = document.getElementById('btn-admin-invite-create');
    if (createInviteBtn) createInviteBtn.addEventListener('click', createInvite);

    var usersList = document.getElementById('admin-users-list');
    if (usersList) {
        usersList.addEventListener('click', function(e) {
            var target = (e.target as HTMLElement).closest('[data-admin-action="delete-user"]') as HTMLElement | null;
            if (!target) return;
            deleteUser(Number(target.dataset.id), target.dataset.name || '');
        });
    }
    var invitesList = document.getElementById('admin-invites-list');
    if (invitesList) {
        invitesList.addEventListener('click', function(e) {
            var target = (e.target as HTMLElement).closest('[data-admin-action]') as HTMLElement | null;
            if (!target) return;
            var id = Number(target.dataset.id);
            if (target.dataset.adminAction === 'revoke-invite') {
                revokeInvite(id);
            } else if (target.dataset.adminAction === 'copy-invite') {
                var inv = invitesCache.filter(function(i) { return i.id === id; })[0];
                if (inv) copyText(inviteLink(inv.code)).then(function() { toast('Invite link copied', 'success'); });
            } else if (target.dataset.adminAction === 'send-invite-email') {
                sendInviteEmail(id, target as HTMLButtonElement);
            }
        });
    }
}
