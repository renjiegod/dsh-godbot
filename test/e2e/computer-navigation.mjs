export async function openTerminalAndDesktop(page) {
  const goLauncher = page.locator('.gb-computer-controls-trigger')
  const remote = /^(?:Remote Access|远程访问|Accès à distance)$/u
  const opener = page.getByRole('button', { name: remote })
  await opener.waitFor()
  await opener.click()
  if (await goLauncher.count()) {
    const title = /^(?:Terminal & desktop|终端与桌面|Terminal et bureau)$/u
    await page.getByRole('dialog', { name: remote })
      .getByRole('button', { name: title }).click()
    return page.getByRole('dialog', { name: title })
  }
  return page.getByRole('dialog', { name: remote })
}
