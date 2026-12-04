/**
 * Whether a URL may leave the app for the user's browser.
 *
 * Only web links. A `file:` URL would open a local file in its default
 * handler, and an arbitrary scheme hands the string to whatever app claims it,
 * and these URLs can come from agent output, markdown in a repo or an MCP
 * server's elicitation.
 */
export function isWebURL(url: string): boolean {
  let parsed: URL
  try {
    parsed = new URL(url)
  } catch {
    return false
  }
  return parsed.protocol === 'https:' || parsed.protocol === 'http:'
}
