import assert from 'node:assert/strict'
import { test } from 'node:test'

import { isWebURL } from '../src/main/external-url.ts'

test('web links may open in the browser', () => {
  assert.equal(isWebURL('https://example.com/a?b=c'), true)
  assert.equal(isWebURL('http://127.0.0.1:7655/'), true)
  assert.equal(isWebURL('HTTPS://EXAMPLE.COM'), true)
})

test('every other scheme stays in the app', () => {
  for (const url of [
    'file:///etc/passwd',
    'javascript:alert(1)',
    'data:text/html,<script>alert(1)</script>',
    'smb://attacker/share',
    'vscode://file/etc/passwd',
    'helios://pair?token=x',
    'httpsx://example.com',
    'not a url',
    '',
  ]) {
    assert.equal(isWebURL(url), false, url)
  }
})
