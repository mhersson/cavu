import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState, type ReactNode } from 'react'
import { expect, it, vi } from 'vitest'
import Dialog from './Dialog.tsx'

it('the dialog is named by its title', () => {
  render(<Dialog title="New task" onClose={() => {}}>body</Dialog>)
  expect(screen.getByRole('dialog', { name: 'New task' })).toHaveAttribute('aria-modal', 'true')
})

it('Escape closes the dialog', async () => {
  const onClose = vi.fn()
  render(<Dialog title="New task" onClose={onClose}>body</Dialog>)
  await userEvent.keyboard('{Escape}')
  expect(onClose).toHaveBeenCalledTimes(1)
})

// A page with a control before the dialog's opener and one after it, as a task page's Edit and Start are.
function Page({ children }: { children: (close: () => void) => ReactNode }) {
  const [open, setOpen] = useState(false)
  return (
    <>
      <button>Before</button>
      <button onClick={() => setOpen(true)}>Open</button>
      <button>After</button>
      {open && (
        <Dialog title="Pick" onClose={() => setOpen(false)}>
          {children(() => setOpen(false))}
        </Dialog>
      )}
    </>
  )
}

it('the dialog takes the focus, keeps Tab and Shift+Tab inside it, and gives the focus back to its opener when it closes', async () => {
  const user = userEvent.setup()
  render(<Page>{(close) => <><button>One</button><button>Two</button><button onClick={close}>Close</button></>}</Page>)
  await user.click(screen.getByRole('button', { name: 'Open' }))
  expect(document.activeElement).toBe(screen.getByRole('dialog'))

  const seen: (string | null)[] = []
  for (let i = 0; i < 4; i++) {
    await user.tab()
    seen.push(document.activeElement!.textContent)
  }
  for (let i = 0; i < 4; i++) {
    await user.tab({ shift: true })
    seen.push(document.activeElement!.textContent)
  }
  expect(seen).toEqual(['One', 'Two', 'Close', 'One', 'Close', 'Two', 'One', 'Close'])

  await user.keyboard('{Escape}')
  expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Open' }))
  await user.click(screen.getByRole('button', { name: 'Open' }))
  await user.click(screen.getByRole('button', { name: 'Close' }))
  expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Open' }))
})

it('a field that takes the focus as the dialog opens keeps it', async () => {
  const user = userEvent.setup()
  render(<Page>{() => <input aria-label="Name" autoFocus />}</Page>)
  await user.click(screen.getByRole('button', { name: 'Open' }))
  expect(document.activeElement).toBe(screen.getByRole('textbox', { name: 'Name' }))
})

it('Tab reaches a group of radios once, at its checked one, and does not leave the dialog from it', async () => {
  const user = userEvent.setup()
  render(
    <Page>
      {() => (
        <>
          {['A', 'B', 'C'].map((n) => <label key={n}><input type="radio" name="pick" defaultChecked={n === 'B'} />{n}</label>)}
          <button>Add</button>
        </>
      )}
    </Page>,
  )
  await user.click(screen.getByRole('button', { name: 'Open' }))
  await user.tab()
  expect(document.activeElement).toBe(screen.getByRole('radio', { name: 'B' }))
  await user.tab({ shift: true })
  expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Add' }))
  await user.tab()
  expect(document.activeElement).toBe(screen.getByRole('radio', { name: 'B' }))
})
