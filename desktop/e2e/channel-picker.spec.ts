// Putting a session into a channel that already exists, and closing one that
// is finished. See docs/specs/60-group-chat.md.
import type { Page } from '@playwright/test'

import { ALPHA as ALPHA_ID, BETA as BETA_ID, resetChannels, seedChannel } from './daemon.ts'
import { expect, test } from './fixtures.ts'

test.beforeEach(() => {
  resetChannels()
})

/** Right-click the first session row, which is where the menu hangs off. */
async function openRowMenu(window: Page): Promise<void> {
  await expect(window.locator('.session-row').first()).toBeVisible()
  await window.locator('.session-row').first().click({ button: 'right' })
}

async function openChannels(window: Page): Promise<void> {
  await window.locator('.rail-item[aria-label="Channels"]').click()
}

test('the row menu asks which channel, and the list is searchable', async ({ window }) => {
  seedChannel({ id: 'ch_1', name: 'api-redesign', members: [BETA_ID] })
  seedChannel({ id: 'ch_2', name: 'flaky-hooks-test', members: [BETA_ID] })

  await openRowMenu(window)
  await window.getByText('Add to channel…').click()

  // A submenu would be a scroll at thirty channels. The field is the point.
  await expect(window.locator('.quick-input')).toBeFocused()
  await expect(window.locator('.quick-row')).toHaveCount(3) // two, and "New channel"

  await window.keyboard.type('flaky')
  await expect(window.locator('.quick-row')).toHaveCount(2)
  await expect(window.locator('.quick-row').first()).toContainText('flaky-hooks-test')
})

test('a channel is findable by who is in it, not only by its name', async ({ window }) => {
  seedChannel({ id: 'ch_1', name: 'api-redesign', members: [BETA_ID] })

  await openRowMenu(window)
  await window.getByText('Add to channel…').click()
  // "Beta" is a member's title, not the channel's name. Somebody looking for
  // the conversation a session is in searches for the session.
  await window.keyboard.type('Beta')

  await expect(window.locator('.quick-row').first()).toContainText('api-redesign')
})

test('Enter puts the session in the channel', async ({ window, daemon }) => {
  seedChannel({ id: 'ch_1', name: 'api-redesign', members: [BETA_ID] })

  await openRowMenu(window)
  await window.getByText('Add to channel…').click()
  // The channel, and "New channel". Enter before the list arrives picks the
  // only row there is, which makes a channel rather than joining one.
  await expect(window.locator('.quick-row')).toHaveCount(2)
  await window.keyboard.press('Enter')

  await expect.poll(() => daemon.writes().filter((write) => write.kind === 'join').length).toBe(1)
  const joined = daemon.writes().filter((write) => write.kind === 'join')
  if (joined[0]?.kind === 'join') expect(joined[0].channelId).toBe('ch_1')

  // Having done it, the app shows the conversation it was done to.
  await expect(window.locator('.channel')).toBeVisible()
})

// Searching and creating are one gesture: a name that matched nothing is the
// name of the channel you meant to make.
test('a name that matches nothing offers to create it', async ({ window, daemon }) => {
  seedChannel({ id: 'ch_1', name: 'api-redesign', members: [BETA_ID] })

  await openRowMenu(window)
  await window.getByText('Add to channel…').click()
  await window.keyboard.type('orders-migration')

  await expect(window.locator('.quick-row')).toHaveCount(1)
  await expect(window.locator('.quick-row.new-channel')).toContainText('orders-migration')
  await window.keyboard.press('Enter')

  await expect.poll(() => daemon.writes().filter((write) => write.kind === 'channel').length).toBe(1)
  const made = daemon.writes().filter((write) => write.kind === 'channel')
  if (made[0]?.kind === 'channel') expect(made[0].name).toBe('orders-migration')
})

test('a closed channel is not somewhere to put anybody', async ({ window }) => {
  seedChannel({ id: 'ch_1', name: 'api-redesign', members: [BETA_ID], archived: true })
  seedChannel({ id: 'ch_2', name: 'flaky-hooks-test', members: [BETA_ID] })

  await openRowMenu(window)
  await window.getByText('Add to channel…').click()

  // The daemon refuses the join, so offering it would be offering an error.
  await expect(window.locator('.quick-list')).not.toContainText('api-redesign')
  await expect(window.locator('.quick-list')).toContainText('flaky-hooks-test')
})

test('Escape closes the picker and adds nobody', async ({ window, daemon }) => {
  seedChannel({ id: 'ch_1', name: 'api-redesign', members: [BETA_ID] })

  await openRowMenu(window)
  await window.getByText('Add to channel…').click()
  await expect(window.locator('.quick')).toBeVisible()
  await window.keyboard.press('Escape')

  await expect(window.locator('.quick')).toBeHidden()
  expect(daemon.writes().filter((write) => write.kind === 'join')).toHaveLength(0)
})

test('closing a channel puts it away, and it can be read back', async ({ window, daemon }) => {
  seedChannel({ id: 'ch_1', name: 'api-redesign', members: [ALPHA_ID] })
  await openChannels(window)

  await window.locator('.channel-row').click({ button: 'right' })
  await window.getByText('Close', { exact: true }).click()

  await expect.poll(() => daemon.writes().filter((write) => write.kind === 'archive').length).toBe(1)
  const archived = daemon.writes().filter((write) => write.kind === 'archive')
  if (archived[0]?.kind === 'archive') expect(archived[0].archived).toBe(true)

  // Out of the list, but not gone: it is under a disclosure that starts shut.
  await expect(window.locator('.channel-row')).toHaveCount(0)
  await expect(window.locator('.channel-closed-head')).toContainText('Closed (1)')
  await window.locator('.channel-closed-head').click()
  await expect(window.locator('.channel-row')).toHaveCount(1)
})

// Read-only is the promise archiving makes. A composer that took text and then
// had it refused would be worse than none at all.
test('a closed channel has no composer, and says why', async ({ window }) => {
  seedChannel({
    id: 'ch_1',
    name: 'api-redesign',
    members: [ALPHA_ID],
    archived: true,
    messages: [{ author: 'user', from: 'user', body: 'that is the last of it' }],
  })
  await openChannels(window)
  await window.locator('.channel-closed-head').click()
  await window.locator('.channel-row').click()

  await expect(window.locator('.channel textarea')).toHaveCount(0)
  await expect(window.locator('.channel-closed-note')).toContainText('takes no more messages')
  // What was said is still there to read.
  await expect(window.locator('.channel-msg')).toContainText('that is the last of it')
})

// Renaming is the alternative to deleting a channel and starting again, which
// throws away the conversation. It edits on the row, because window.prompt
// throws in Electron and a dialog would do nothing at all.
test('a channel is renamed on its row', async ({ window, daemon }) => {
  seedChannel({ id: 'ch_1', name: 'api-redesing', members: [ALPHA_ID] })
  await openChannels(window)

  await window.locator('.channel-row').click({ button: 'right' })
  await window.getByText('Rename', { exact: true }).click()

  const field = window.locator('.channel-name-field')
  await expect(field).toBeFocused()
  await expect(field).toHaveValue('api-redesing')
  await field.fill('api-redesign')
  await window.keyboard.press('Enter')

  await expect.poll(() => daemon.writes().filter((write) => write.kind === 'rename').length).toBe(1)
  const renamed = daemon.writes().filter((write) => write.kind === 'rename')
  if (renamed[0]?.kind === 'rename') expect(renamed[0].name).toBe('api-redesign')
  await expect(window.locator('.channel-row')).toContainText('api-redesign')
})

test('Escape leaves the name alone', async ({ window, daemon }) => {
  seedChannel({ id: 'ch_1', name: 'api-redesign', members: [ALPHA_ID] })
  await openChannels(window)

  await window.locator('.channel-row').click({ button: 'right' })
  await window.getByText('Rename', { exact: true }).click()
  await window.locator('.channel-name-field').fill('something else')
  await window.keyboard.press('Escape')

  expect(daemon.writes().filter((write) => write.kind === 'rename')).toHaveLength(0)
  await expect(window.locator('.channel-row')).toContainText('api-redesign')
})

// An unnamed channel is shown by its members. Seeding the field with that
// would invite somebody to accept a name they never chose.
test('an unnamed channel opens the field empty', async ({ window }) => {
  seedChannel({ id: 'ch_1', members: [ALPHA_ID, BETA_ID] })
  await openChannels(window)

  await window.locator('.channel-row').click({ button: 'right' })
  await window.getByText('Rename', { exact: true }).click()

  await expect(window.locator('.channel-name-field')).toHaveValue('')
})

test('Reopen brings the composer back', async ({ window, daemon }) => {
  seedChannel({ id: 'ch_1', name: 'api-redesign', members: [ALPHA_ID], archived: true })
  await openChannels(window)
  await window.locator('.channel-closed-head').click()
  await window.locator('.channel-row').click()

  await window.locator('.channel-closed-note button').click()

  await expect.poll(() => daemon.writes().filter((write) => write.kind === 'archive').length).toBe(1)
  const archived = daemon.writes().filter((write) => write.kind === 'archive')
  if (archived[0]?.kind === 'archive') expect(archived[0].archived).toBe(false)
  await expect(window.locator('.channel textarea')).toBeVisible()
})

// A channel opened with the question that prompted it saves its members a round
// trip: the joining prompt carries the message, so nobody has to go and fetch
// it. The daemon has taken one since the first cut; the picker never offered it.
test('a new channel can be opened with something to say', async ({ window, daemon }) => {
  await openRowMenu(window)
  await window.getByText('Add to channel…').click()
  await window.keyboard.type('orders-migration')
  await window.locator('.quick-message').fill('align on {items, next} before Friday')
  await window.locator('.quick-message').press('Enter')

  await expect.poll(() => daemon.writes().filter((write) => write.kind === 'channel').length).toBe(1)
  const made = daemon.writes().filter((write) => write.kind === 'channel')
  if (made[0]?.kind === 'channel') {
    expect(made[0].name).toBe('orders-migration')
    expect(made[0].message).toBe('align on {items, next} before Friday')
  }
})

// Posted after the joins, so it reaches the people it was written for rather
// than only the ones already there.
test('adding to a channel can carry a message too', async ({ window, daemon }) => {
  seedChannel({ id: 'ch_1', name: 'api-redesign', members: [BETA_ID] })
  await openRowMenu(window)
  await window.getByText('Add to channel…').click()
  await window.locator('.quick-message').fill('bringing you in on this')
  await window.locator('.quick-message').press('Enter')

  await expect.poll(() => daemon.writes().filter((write) => write.kind === 'post').length).toBe(1)
  expect(daemon.writes().filter((write) => write.kind === 'join')).toHaveLength(1)
  const posted = daemon.writes().filter((write) => write.kind === 'post')
  if (posted[0]?.kind === 'post') expect(posted[0].message).toBe('bringing you in on this')
})
