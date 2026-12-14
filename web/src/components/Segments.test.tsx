import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { useState } from 'react'
import Segments from './Segments.tsx'

function Picker() {
  const [mode, setMode] = useState('')
  return (
    <>
      <Segments label="Mode" value={mode} options={[['one', 'One'], ['two', 'Two']]} onChange={setMode} />
      <button>Next</button>
    </>
  )
}

test('one Tab stop with or without a selection, and arrows wrap and select', async () => {
  const user = userEvent.setup()
  render(<Picker />)
  const [one, two] = screen.getAllByRole('radio')
  await user.tab()
  expect(one).toHaveFocus()
  await user.keyboard('{ArrowLeft}')
  expect(two).toHaveFocus()
  expect(two).toHaveAttribute('aria-checked', 'true')
  await user.keyboard('{ArrowDown}')
  expect(one).toHaveFocus()
  expect(one).toHaveAttribute('aria-checked', 'true')
  await user.tab()
  expect(screen.getByRole('button')).toHaveFocus()
})
