const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

const script = fs.readFileSync(path.join(__dirname, 'static/transfer-notice.js'), 'utf8');

function render(storage) {
    const notice = {removed: false, remove() { this.removed = true; }};
    const button = {style: {display: 'none'}, addEventListener(event, callback) { this.click = callback; }};
    const warnings = [];
    vm.runInNewContext(script, {
        document: {getElementById: id => id === 'transfer-notice' ? notice : button},
        window: {localStorage: storage},
        console: {warn: (...args) => warnings.push(args)}
    });
    return {notice, button, warnings};
}

test('dismissal persists in this browser', () => {
    const values = new Map();
    const storage = {getItem: key => values.get(key), setItem: (key, value) => values.set(key, value)};
    const first = render(storage);
    assert.equal(first.notice.removed, false);
    assert.equal(first.button.style.display, '');
    first.button.click();
    assert.equal(first.notice.removed, true);
    assert.equal(render(storage).notice.removed, true);
});

test('notice remains dismissible when storage is unavailable', () => {
    const storage = {
        getItem() { throw new Error('blocked'); },
        setItem() { throw new Error('blocked'); }
    };
    const page = render(storage);
    assert.equal(page.notice.removed, false);
    page.button.click();
    assert.equal(page.notice.removed, true);
    assert.equal(page.warnings.length, 2);
    assert.equal(render(storage).notice.removed, false);
});
