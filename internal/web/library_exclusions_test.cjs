const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

function library() {
    const listeners = new Map();
    const elements = new Map();
    function element(id, classes = []) {
        const el = {
            id, checked: false, disabled: false, hidden: false, textContent: '',
            dataset: {}, classList: {contains: name => classes.includes(name)},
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
        'exclusion-remove', 'exclusion-keep', 'exclusion-cancel'
    ]) element(id);
    element('library-selection').dataset.total = '55';
    const body = element('body');
    const document = element('document');
    document.body = body;
    document.getElementById = id => elements.get(id);
    document.querySelectorAll = selector => {
        if (selector === '.select-library-book') return [box];
        if (selector === '.lib-filter') return [search];
        return [];
    };
    vm.runInNewContext(fs.readFileSync(path.join(__dirname, 'static/library-exclusions.js'), 'utf8'), {
        document, URLSearchParams
    });
    function fire(scope, name, target, detail = {}) {
        for (const callback of listeners.get(scope + ':' + name) || []) {
            callback({target, detail});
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
    return {elements, search, box, fire, request, swap};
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
