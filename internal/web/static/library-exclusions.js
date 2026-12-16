(function () {
    'use strict';

    var allMatching = false;
    var holdToken = '';
    var busy = false;
    var filtersPending = false;
    var dialog = document.getElementById('exclusion-dialog');
    var renderedFilters = controlQuery();
    var requestFilters = new WeakMap();

    function checkboxes() {
        return Array.from(document.querySelectorAll('.select-library-book'));
    }

    function updateSelection() {
        var root = document.getElementById('library-selection');
        if (!root) return;
        var boxes = checkboxes();
        var selected = boxes.filter(function (box) { return box.checked; }).length;
        var total = Number(root.dataset.total);
        var page = document.getElementById('select-library-page');
        page.disabled = filtersPending || boxes.length === 0;
        boxes.forEach(function (box) { box.disabled = filtersPending; });
        page.checked = boxes.length > 0 && selected === boxes.length;
        page.indeterminate = selected > 0 && selected < boxes.length;
        document.getElementById('selection-count').textContent = filtersPending
            ? 'Waiting for updated filters'
            : allMatching
            ? 'All ' + total + ' matching books selected'
            : selected + ' books selected on this page';
        document.getElementById('select-all-matching').hidden =
            filtersPending || allMatching || !page.checked || total <= boxes.length;
        document.getElementById('exclude-selected').disabled = filtersPending || selected === 0;
        document.getElementById('restore-selected').disabled = filtersPending || selected === 0;
    }

    function controlQuery() {
        var query = new URLSearchParams();
        document.querySelectorAll('.lib-filter').forEach(function (element) {
            if (element.name && element.value) query.set(element.name, element.value);
        });
        return query.toString();
    }

    function filterQuery() {
        return document.getElementById('library-selection').dataset.filterQuery || '';
    }

    function libraryURL() {
        var root = document.getElementById('library-selection');
        var query = new URLSearchParams(filterQuery());
        if (root.dataset.page) query.set('page', root.dataset.page);
        return '/library?' + query.toString();
    }

    function selectedBooks(id) {
        if (id) return {ids: [Number(id)], all_matching: false};
        if (allMatching) return {ids: [], all_matching: true};
        return {
            ids: checkboxes().filter(function (box) { return box.checked; })
                .map(function (box) { return Number(box.value); }),
            all_matching: false
        };
    }

    async function post(url, data) {
        var response = await window.apiFetch(url, {
            method: 'POST',
            headers: {'Content-Type': 'application/json'},
            body: JSON.stringify(data)
        });
        var result = await response.json();
        if (!response.ok) {
            var error = new Error(result.error || 'Request failed');
            error.status = response.status;
            error.restored = result.restored;
            throw error;
        }
        return result;
    }

    function setBusy(value) {
        busy = value;
        document.querySelectorAll('#exclusion-dialog button').forEach(function (button) {
            button.disabled = value;
        });
    }

    async function prepare(id) {
        if (busy) return;
        setBusy(true);
        try {
            var result = await post('/api/library/exclusions/prepare?' + filterQuery(), selectedBooks(id));
            holdToken = result.token;
            var preview = result.preview;
            document.getElementById('exclusion-summary').textContent =
                preview.selected + ' books selected; ' + preview.waiting + ' waiting downloads are held.';
            document.getElementById('exclusion-active').textContent = preview.active.length
                ? preview.active.length + ' jobs were already active and will continue. Cancel them manually if desired:'
                : 'No selected downloads were active when the hold was acquired.';
            var list = document.getElementById('exclusion-active-list');
            list.replaceChildren();
            preview.active.forEach(function (title) {
                var li = document.createElement('li');
                li.textContent = title;
                list.appendChild(li);
            });
            document.getElementById('exclusion-error').textContent = '';
            dialog.showModal();
        } catch (error) {
            window.alert(error.message);
        } finally {
            setBusy(false);
        }
    }

    async function finish(apply, removeWaiting) {
        if (busy || !holdToken) return;
        setBusy(true);
        try {
            await post('/api/library/exclusions/finish', {
                token: holdToken, apply: apply, remove_waiting: removeWaiting
            });
            holdToken = '';
            dialog.close();
            if (apply) window.location.assign(libraryURL());
        } catch (error) {
            if (!apply || error.status === 409) {
                holdToken = '';
                dialog.close();
                window.alert(error.message + (!apply && error.status !== 409
                    ? ' Waiting jobs will resume when the hold expires.' : ''));
                return;
            }
            document.getElementById('exclusion-error').textContent = error.message +
                ' Please try again; waiting jobs will resume when the hold expires.';
        } finally {
            setBusy(false);
        }
    }

    async function restore(id) {
        if (busy) return;
        setBusy(true);
        try {
            await post('/api/library/exclusions/restore?' + filterQuery(), selectedBooks(id));
            window.location.assign(libraryURL());
        } catch (error) {
            window.alert(error.message);
            if (error.restored) window.location.assign(libraryURL());
        } finally {
            setBusy(false);
        }
    }

    document.addEventListener('change', function (event) {
        if (event.target.id === 'select-library-page') {
            allMatching = false;
            checkboxes().forEach(function (box) { box.checked = event.target.checked; });
            updateSelection();
        } else if (event.target.classList.contains('select-library-book')) {
            allMatching = false;
            updateSelection();
        }
    });

    function invalidateSelection(event) {
        if (!event.target.classList.contains('lib-filter')) return;
        filtersPending = controlQuery() !== renderedFilters;
        if (!filtersPending) return;
        allMatching = false;
        checkboxes().forEach(function (box) { box.checked = false; });
        updateSelection();
    }
    document.addEventListener('input', invalidateSelection);
    document.addEventListener('change', invalidateSelection);

    document.addEventListener('click', function (event) {
        var target = event.target.closest('button');
        if (!target) return;
        if (target.id === 'select-all-matching') {
            allMatching = true;
            updateSelection();
        } else if (target.id === 'exclude-selected') {
            prepare();
        } else if (target.id === 'restore-selected') {
            restore();
        } else if (target.classList.contains('exclude-auto-download')) {
            prepare(target.dataset.bookId);
        } else if (target.classList.contains('restore-auto-download')) {
            restore(target.dataset.bookId);
        }
    });

    document.getElementById('exclusion-remove').addEventListener('click', function () { finish(true, true); });
    document.getElementById('exclusion-keep').addEventListener('click', function () { finish(true, false); });
    document.getElementById('exclusion-cancel').addEventListener('click', function () { finish(false, false); });
    dialog.addEventListener('cancel', function (event) {
        event.preventDefault();
        finish(false, false);
    });
    document.body.addEventListener('htmx:afterSwap', function (event) {
        if (event.detail.target.id === 'book-table') {
            renderedFilters = requestFilters.get(event.detail.xhr);
            filtersPending = controlQuery() !== renderedFilters;
            allMatching = false;
            updateSelection();
        } else if (event.detail.target.id.startsWith('book-row-')) {
            allMatching = false;
            updateSelection();
        }
    });
    document.body.addEventListener('htmx:beforeRequest', function (event) {
        if (event.detail.target && event.detail.target.id === 'book-table') {
            requestFilters.set(event.detail.xhr, controlQuery());
        }
    });
    document.body.addEventListener('htmx:responseError', function (event) {
        if (event.detail.target && event.detail.target.id === 'book-table') {
            document.getElementById('selection-count').textContent = 'Could not apply filters; try again.';
        }
    });
    updateSelection();
})();
