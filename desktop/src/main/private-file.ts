import fs from 'node:fs'

/**
 * Writes a file only its owner can read.
 *
 * writeFileSync applies `mode` only when it creates the file, so one that an
 * older build or a restore left 0644 would stay readable by every local user.
 * The chmod after the write is what makes the mode true either way.
 */
export function writePrivateFile(file: string, data: string): void {
  fs.writeFileSync(file, data, { mode: 0o600 })
  fs.chmodSync(file, 0o600)
}
