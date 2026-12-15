// Shared modal dialogs: confirmation + one-time secret reveal.
import { copyText } from './api';
import { toast } from './toast';

export function showConfirmModal(message: string, okText?: string): Promise<boolean> {
    return new Promise(function(resolve) {
        var modalEl = document.getElementById('confirm-modal') as HTMLElement | null;
        var bodyEl = document.getElementById('confirm-modal-body');
        var okBtn = document.getElementById('confirm-modal-ok');
        var cancelBtn = document.getElementById('confirm-modal-cancel');
        if (!modalEl || !bodyEl || !okBtn || !cancelBtn) {
            resolve(false);
            return;
        }

        bodyEl.textContent = message;
        okBtn.textContent = okText || 'Confirm';

        var modal = new bootstrap.Modal(modalEl);
        modal.show();

        function cleanup() {
            modal.hide();
            okBtn!.removeEventListener('click', onOk);
            cancelBtn!.removeEventListener('click', onCancel);
            modalEl!.removeEventListener('hidden.bs.modal', onHide);
        }
        function onOk() { cleanup(); resolve(true); }
        function onCancel() { cleanup(); resolve(false); }
        function onHide() { cleanup(); resolve(false); }

        okBtn.addEventListener('click', onOk);
        cancelBtn.addEventListener('click', onCancel);
        modalEl.addEventListener('hidden.bs.modal', onHide);
    });
}

// showSecretModal reveals a one-time secret (e.g. an API token) in a modal
// with a copy button, instead of a blocking alert() where it can't be copied.
export function showSecretModal(title: string, message: string, secret: string): void {
    var modalEl = document.getElementById('secret-modal') as HTMLElement | null;
    var titleEl = document.getElementById('secret-modal-title');
    var msgEl = document.getElementById('secret-modal-message');
    var valueEl = document.getElementById('secret-modal-value') as HTMLInputElement | null;
    var copyBtn = document.getElementById('secret-modal-copy');
    if (!modalEl || !titleEl || !msgEl || !valueEl || !copyBtn) {
        toast(message + ' ' + secret, 'info');
        return;
    }

    titleEl.textContent = title;
    msgEl.textContent = message;
    valueEl.value = secret;
    copyBtn.onclick = function() {
        valueEl!.select();
        copyText(secret).then(function() {
            toast('Copied to clipboard', 'success');
        }).catch(function() {
            toast('Copy failed — select the token and copy manually', 'error');
        });
    };

    var modal = new bootstrap.Modal(modalEl);
    modal.show();
    modalEl.addEventListener('shown.bs.modal', function onShown() {
        modalEl!.removeEventListener('shown.bs.modal', onShown);
        valueEl!.focus();
        valueEl!.select();
    });
}
