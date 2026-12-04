export async function openTerminalAndDesktop(page) {
  const computers = page.locator('.gb-computer-controls-trigger')
  const remote = /^(?:Remote computers|远程电脑|Ordinateurs distants)$/u
  const legacy = page.getByRole('button', { name: remote })
  const opener = computers.or(legacy)
  await opener.waitFor()
  await opener.click()
  if (await computers.count()) {
    const title = /^(?:Terminal & desktop|终端与桌面|Terminal et bureau)$/u
    await page.getByRole('dialog', { name: /^(?:Computers|电脑|Ordinateurs)$/u })
      .getByRole('button', { name: title }).click()
    return page.getByRole('dialog', { name: title })
  }
  return page.getByRole('dialog', { name: remote })
}
