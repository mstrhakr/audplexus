const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

function library(options = {}) {
    const listeners = new Map();
    const elements = new Map();
    const calls = [];
    const alerts = [];
    const navigations = [];
    const responses = [...(options.responses || [])];
    function element(id, classes = []) {
        const el = {
            id, checked: false, disabled: false, hidden: false, textContent: '',
            dataset: {}, classList: {contains: name => classes.includes(name)},
            closest() { return this; },
            addEventListener(name, callback) {
                const key = id + ':' + name;
                listeners.set(key, [...(listeners.get(key) || []), callback]);
            }
        };
        elements.set(id, el);
        return el;
    }
    const search = element('search', ['lib-filter']);
    search.name = 'search';
    search.value = '';
    const box = element('book', ['select-library-book']);
    box.value = '1';
    for (const id of [
        'select-library-page', 'selection-count', 'select-all-matching',
        'exclude-selected', 'restore-selected', 'exclusion-dialog',
        'exclusion-remove', 'exclusion-keep', 'exclusion-cancel',
        'exclusion-summary', 'exclusion-active', 'exclusion-active-list', 'exclusion-error'
    ]) element(id);
    const root = element('library-selection');
    root.dataset.total = '55';
    root.dataset.filterQuery = options.filterQuery || '';
    root.dataset.page = options.page || '1';
    const dialog = elements.get('exclusion-dialog');
    dialog.open = false;
    dialog.showModal = () => { dialog.open = true; };
    dialog.close = () => { dialog.open = false; };
    elements.get('exclusion-active-list').replaceChildren = () => {};
    const body = element('body');
    const document = element('document');
    document.body = body;
    document.getElementById = id => elements.get(id);
    document.querySelectorAll = selector => {
        if (selector === '.select-library-book') return [box];
        if (selector === '.lib-filter') return [search];
        return [];
    };
    const window = {
        async apiFetch(url, request) {
            calls.push({url, request});
            const response = responses.shift();
            if (response instanceof Error) throw response;
            return response || {ok: true, json: async () => ({})};
        },
        alert: message => alerts.push(message),
        location: {assign: url => navigations.push(url)}
    };
    vm.runInNewContext(fs.readFileSync(path.join(__dirname, 'static/library-exclusions.js'), 'utf8'), {
        document, URLSearchParams, window
    });
    function fire(scope, name, target, detail = {}) {
        for (const callback of listeners.get(scope + ':' + name) || []) {
            callback({target, detail, preventDefault() {}});
        }
    }
    function swap(xhr) {
        fire('body', 'htmx:afterSwap', null, {target: {id: 'book-table'}, xhr});
    }
    function request() {
        const xhr = {};
        fire('body', 'htmx:beforeRequest', null, {target: {id: 'book-table'}, xhr});
        return xhr;
    }
    return {elements, search, box, fire, request, swap, calls, alerts, navigations};
}

function response(data, status = 200) {
    return {ok: status >= 200 && status < 300, status, json: async () => data};
}

function flush() {
    return new Promise(resolve => setImmediate(resolve));
}

test('search blur after a completed search does not disable selection', () => {
    const page = library();
    page.search.value = 'books';
    page.fire('document', 'input', page.search);
    page.swap(page.request());
    page.box.checked = true;
    page.fire('document', 'change', page.box);
    page.fire('document', 'change', page.search);
    assert.equal(page.box.checked, true);
    assert.equal(page.box.disabled, false);
    assert.equal(page.elements.get('exclude-selected').disabled, false);
});

test('a stale response cannot enable selection for newer filters', () => {
    const page = library();
    page.search.value = 'first';
    page.fire('document', 'input', page.search);
    const first = page.request();
    page.search.value = 'second';
    page.fire('document', 'input', page.search);
    page.swap(first);
    assert.equal(page.box.disabled, true);
    assert.equal(page.elements.get('exclude-selected').disabled, true);
    page.swap(page.request());
    assert.equal(page.box.disabled, false);
});

test('all-matching selection is cleared when filters change', () => {
    const page = library();
    const selectPage = page.elements.get('select-library-page');
    selectPage.checked = true;
    page.fire('document', 'change', selectPage);
    const selectAll = page.elements.get('select-all-matching');
    assert.equal(selectAll.hidden, false);
    selectAll.closest = () => selectAll;
    page.fire('document', 'click', selectAll);
    assert.equal(page.elements.get('selection-count').textContent, 'All 55 matching books selected');
    page.search.value = 'changed';
    page.fire('document', 'input', page.search);
    assert.equal(page.box.checked, false);
    assert.equal(selectAll.hidden, true);
    page.swap(page.request());
    assert.equal(page.elements.get('selection-count').textContent, '0 books selected on this page');
});

test('a replaced library row updates the selection count and bulk actions', () => {
    const page = library();
    page.box.checked = true;
    page.fire('document', 'change', page.box);
    assert.equal(page.elements.get('exclude-selected').disabled, false);
    page.box.checked = false;
    page.fire('body', 'htmx:afterSwap', null, {target: {id: 'book-row-1'}});
    assert.equal(page.elements.get('selection-count').textContent, '0 books selected on this page');
    assert.equal(page.elements.get('exclude-selected').disabled, true);
});

test('all-matching restore uses rendered filters and returns to the same page', async () => {
    const page = library({filterQuery: 'account=missing&presence_old=out&status=processing', page: '3'});
    const selectPage = page.elements.get('select-library-page');
    selectPage.checked = true;
    page.fire('document', 'change', selectPage);
    page.fire('document', 'click', page.elements.get('select-all-matching'));
    page.fire('document', 'click', page.elements.get('restore-selected'));
    await flush();
    assert.equal(page.calls[0].url, '/api/library/exclusions/restore?account=missing&presence_old=out&status=processing');
    assert.deepEqual(JSON.parse(page.calls[0].request.body), {ids: [], all_matching: true});
    assert.equal(page.navigations[0], '/library?account=missing&presence_old=out&status=processing&page=3');
});

test('failed cancellation closes the dialog and lets the hold expire', async () => {
    const page = library({responses: [
        response({token: 'hold', preview: {selected: 1, waiting: 1, active: []}}),
        new Error('offline')
    ]});
    page.fire('document', 'click', page.elements.get('exclude-selected'));
    await flush();
    assert.equal(page.elements.get('exclusion-dialog').open, true);
    page.fire('exclusion-cancel', 'click');
    await flush();
    assert.equal(page.elements.get('exclusion-dialog').open, false);
    assert.match(page.alerts[0], /hold expires/);
    page.fire('exclusion-cancel', 'click');
    await flush();
    assert.equal(page.calls.length, 2);
});

test('failed apply remains open for retry and successful apply preserves page', async () => {
    const page = library({filterQuery: 'status=new', page: '2', responses: [
        response({token: 'hold', preview: {selected: 1, waiting: 1, active: []}}),
        response({error: 'try again'}, 500),
        response({removed: 1})
    ]});
    page.fire('document', 'click', page.elements.get('exclude-selected'));
    await flush();
    page.fire('exclusion-remove', 'click');
    await flush();
    assert.equal(page.elements.get('exclusion-dialog').open, true);
    assert.match(page.elements.get('exclusion-error').textContent, /try again/);
    page.fire('exclusion-remove', 'click');
    await flush();
    assert.equal(page.elements.get('exclusion-dialog').open, false);
    assert.equal(page.navigations[0], '/library?status=new&page=2');
});

test('a partial restore failure reports the error and refreshes the page', async () => {
    const page = library({filterQuery: 'excluded=yes', page: '4', responses: [
        response({error: 'could not queue', restored: 1}, 500)
    ]});
    page.fire('document', 'click', page.elements.get('restore-selected'));
    await flush();
    assert.equal(page.alerts[0], 'could not queue');
    assert.equal(page.navigations[0], '/library?excluded=yes&page=4');
});
