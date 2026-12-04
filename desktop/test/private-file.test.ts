import assert from 'node:assert/strict'
import fs from 'node:fs'
import os from 'node:os'
import path from 'node:path'
import { test } from 'node:test'

import { writePrivateFile } from '../src/main/private-file.ts'

test('a file that already exists with a loose mode is tightened', { skip: process.platform === 'win32' }, () => {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'helios-private-'))
  try {
    const file = path.join(dir, 'hosts.json')
    fs.writeFileSync(file, '[]', { mode: 0o644 })
    fs.chmodSync(file, 0o644)

    writePrivateFile(file, '[{"secret":"seed"}]')

    assert.equal(fs.statSync(file).mode & 0o777, 0o600)
    assert.equal(fs.readFileSync(file, 'utf8'), '[{"secret":"seed"}]')
  } finally {
    fs.rmSync(dir, { recursive: true, force: true })
  }
})
