(function () {
    var notice = document.getElementById('transfer-notice');
    var dismiss = document.getElementById('transfer-notice-dismiss');
    var key = 'audplexus-organization-transfer-dismissed';

    try {
        if (window.localStorage.getItem(key) === '1') {
            notice.remove();
            return;
        }
    } catch (error) {
        console.warn('Unable to read transfer notice preference:', error);
    }

    dismiss.style.display = '';
    dismiss.addEventListener('click', function () {
        try {
            window.localStorage.setItem(key, '1');
        } catch (error) {
            console.warn('Unable to save transfer notice preference:', error);
        }
        notice.remove();
    });
})();
