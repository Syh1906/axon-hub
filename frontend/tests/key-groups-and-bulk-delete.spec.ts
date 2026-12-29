import { test, expect, type Page } from '@playwright/test'
import { gotoAndEnsureAuth } from './auth.utils'

async function createApiKeyViaUI(page: Page, name: string) {
  const addBtn = page.getByRole('button', { name: /创建 API Key|Create API Key|新建/i })
  await expect(addBtn).toBeVisible({ timeout: 10000 })
  await addBtn.click()

  const dialog = page.getByRole('dialog')
  await expect(dialog).toBeVisible()
  await dialog.getByLabel(/名称|Name/i).fill(name)

  const createBtn = dialog.getByRole('button', { name: /创建|Create|保存|Save/i })
  await createBtn.click()

  const viewDialog = page.getByRole('dialog', { name: /查看 API 密钥|View API Key/i })
  await expect(viewDialog).toBeVisible({ timeout: 10000 })
  await viewDialog.getByRole('button', { name: /Close|关闭/i }).click()
  await expect(viewDialog).not.toBeVisible({ timeout: 10000 })
}

async function expandUngroupedSection(page: Page) {
  const expandUngroupedBtn = page.getByRole('button', { name: /展开未分组|Expand Ungrouped/i })
  if (await expandUngroupedBtn.isVisible({ timeout: 5000 }).catch(() => false)) {
    await expandUngroupedBtn.click()
  }
}

test.describe('Key Groups, AllowedIPs, Bulk Delete & Budget Recovery', () => {
  test('bulk permanent delete keeps selection on cancel and removes keys immediately on confirm', async ({ page }) => {
    await gotoAndEnsureAuth(page, '/project/api-keys')

    const suffix = Date.now().toString().slice(-6)
    const keyA = `pw-bulk-del-a-${suffix}`
    const keyB = `pw-bulk-del-b-${suffix}`

    await createApiKeyViaUI(page, keyA)
    await createApiKeyViaUI(page, keyB)

    const table = page.locator('[data-testid="api-keys-table"], table:has(th), table').first()
    const rowA = table.locator('tbody tr').filter({ hasText: keyA })
    const rowB = table.locator('tbody tr').filter({ hasText: keyB })
    await expect(rowA).toBeVisible()
    await expect(rowB).toBeVisible()

    const checkboxA = rowA.getByRole('checkbox').first()
    const checkboxB = rowB.getByRole('checkbox').first()
    await checkboxA.click()
    await checkboxB.click()

    // Floating bulk action bar permanent delete button
    const bulkDeleteBtn = page.getByRole('button', { name: /永久删除|Permanently delete/i })
    await expect(bulkDeleteBtn).toBeVisible()
    await bulkDeleteBtn.click()

    const confirmDialog = page.getByRole('alertdialog').or(page.getByRole('dialog'))
    await expect(confirmDialog).toBeVisible()
    await expect(confirmDialog).toContainText(keyA)
    await expect(confirmDialog).toContainText(keyB)

    // Cancel must keep both rows checked so user can reopen immediately
    await confirmDialog.getByRole('button', { name: /取消|Cancel/i }).click()
    await expect(confirmDialog).not.toBeVisible()
    await expect(checkboxA).toBeChecked()
    await expect(checkboxB).toBeChecked()
    await expect(bulkDeleteBtn).toBeVisible()

    // Reopen and confirm permanent deletion
    await bulkDeleteBtn.click()
    const confirmDialog2 = page.getByRole('alertdialog').or(page.getByRole('dialog'))
    await expect(confirmDialog2).toBeVisible()
    await expect(confirmDialog2).toContainText(keyA)
    await expect(confirmDialog2).toContainText(keyB)

    const deleteReqPromise = page.waitForResponse(
      (res) =>
        res.url().includes('/admin/graphql') &&
        res.request().method() === 'POST' &&
        (res.request().postData() ?? '').includes('deleteAPIKeys'),
      { timeout: 15000 }
    )
    await confirmDialog2.getByRole('button', { name: /永久删除|Permanently delete/i }).click()
    const deleteRes = await deleteReqPromise
    expect(deleteRes.status()).toBe(200)

    await expect(confirmDialog2).not.toBeVisible({ timeout: 10000 })
    await expect(rowA).toHaveCount(0, { timeout: 10000 })
    await expect(rowB).toHaveCount(0, { timeout: 10000 })
  })

  test('ManageDialog & KeySettingsDialog handle null/empty/non-empty allowedIps without crashes or false dirty patches', async ({ page }) => {
    await gotoAndEnsureAuth(page, '/project/api-keys')
    const suffix = Date.now().toString().slice(-6)
    const keyName = `pw-ip-null-${suffix}`
    const renamedKey = `pw-ip-renamed-${suffix}`
    await createApiKeyViaUI(page, keyName)

    await gotoAndEnsureAuth(page, '/project/key-groups')
    await expandUngroupedSection(page)

    const keyRow = page.locator('table table tbody tr').filter({ hasText: keyName })
    await expect(keyRow).toBeVisible({ timeout: 15000 })

    // Part A: Open ManageDialog directly on a key whose allowedIps is null (must not crash)
    await page.getByRole('button', { name: /批量管理|Bulk manage/i }).click()
    await page.getByRole('tab', { name: /密钥|Keys/i }).click()
    await keyRow.getByRole('checkbox').first().click()
    await page.getByRole('button', { name: /编辑设置|Edit settings/i }).click()

    const manageDialog = page.getByRole('dialog')
    await expect(manageDialog).toBeVisible({ timeout: 10000 })
    const ipsFieldCheckbox = manageDialog.getByRole('checkbox', { name: /IP 限制|允许的 IP|IP restrictions/i })
    await ipsFieldCheckbox.click()
    const manageIpsTextarea = manageDialog.locator('textarea').first()
    await expect(manageIpsTextarea).toHaveValue('')
    await manageDialog.getByRole('button', { name: /关闭|Close/i }).first().click()
    await expect(manageDialog).not.toBeVisible({ timeout: 10000 })
    // Exit bulk manage mode
    await page.getByRole('button', { name: /退出批量|Exit bulk mode/i }).click()

    // Part B: Open KeySettingsDialog on the same allowedIps: null key
    await keyRow.getByRole('button', { name: /设置|Settings/i }).click()
    const settingsDialog = page.getByRole('dialog')
    await expect(settingsDialog).toBeVisible()

    const saveBtn = settingsDialog.locator('button[type="submit"]')
    const nameInput = settingsDialog.locator('#single-key-name')
    const ipsInput = settingsDialog.locator('#single-key-ips')

    // Unchanged null allowedIps must keep textarea empty and save button disabled
    await expect(ipsInput).toHaveValue('')
    await expect(saveBtn).toBeDisabled()

    // Rename without touching IPs: payload must NOT include setAllowedIPs
    const capturedPayloads: Array<Record<string, unknown>> = []
    page.on('request', (req) => {
      if (req.url().includes('/admin/graphql') && req.method() === 'POST') {
        const post = req.postData()
        if (post && post.includes('applyKeyManagement')) {
          try {
            capturedPayloads.push(JSON.parse(post) as Record<string, unknown>)
          } catch {
            // ignore
          }
        }
      }
    })

    await nameInput.fill(renamedKey)
    await expect(saveBtn).toBeEnabled()
    await saveBtn.click()
    await expect(settingsDialog).not.toBeVisible({ timeout: 10000 })

    const renameRow = (capturedPayloads[capturedPayloads.length - 1]?.variables as { rows?: Array<Record<string, unknown>> } | undefined)?.rows?.[0]
    expect(renameRow?.name).toBe(renamedKey)
    expect(renameRow?.setAllowedIPs).toBeUndefined()

    // Reopen and set non-empty CIDR -> must send setAllowedIPs: true, allowedIPs: ['10.0.0.1/32']
    const renamedRow = page.locator('table table tbody tr').filter({ hasText: renamedKey })
    await expect(renamedRow).toBeVisible({ timeout: 10000 })
    await renamedRow.getByRole('button', { name: /设置|Settings/i }).click()
    const settingsDialog2 = page.getByRole('dialog')
    await expect(settingsDialog2).toBeVisible()
    await settingsDialog2.locator('#single-key-ips').fill('10.0.0.1/32')
    await settingsDialog2.locator('button[type="submit"]').click()
    await expect(settingsDialog2).not.toBeVisible({ timeout: 10000 })

    const setIPRow = (capturedPayloads[capturedPayloads.length - 1]?.variables as { rows?: Array<Record<string, unknown>> } | undefined)?.rows?.[0]
    expect(setIPRow?.setAllowedIPs).toBe(true)
    expect(setIPRow?.allowedIPs).toEqual(['10.0.0.1/32'])

    // Reopen and explicitly clear IPs -> must send setAllowedIPs: true, allowedIPs: []
    await renamedRow.getByRole('button', { name: /设置|Settings/i }).click()
    const settingsDialog3 = page.getByRole('dialog')
    await expect(settingsDialog3).toBeVisible()
    await expect(settingsDialog3.locator('#single-key-ips')).toHaveValue('10.0.0.1/32')
    await settingsDialog3.locator('#single-key-ips').fill('')
    await settingsDialog3.locator('button[type="submit"]').click()
    await expect(settingsDialog3).not.toBeVisible({ timeout: 10000 })

    const clearIPRow = (capturedPayloads[capturedPayloads.length - 1]?.variables as { rows?: Array<Record<string, unknown>> } | undefined)?.rows?.[0]
    expect(clearIPRow?.setAllowedIPs).toBe(true)
    expect(clearIPRow?.allowedIPs).toEqual([])

    // Cleanup test key
    await renamedRow.getByRole('button', { name: /删除|Delete/i }).click()
    const delDialog = page.getByRole('alertdialog').or(page.getByRole('dialog'))
    await expect(delDialog).toBeVisible()
    await delDialog.getByRole('button', { name: /永久删除|Permanently delete/i }).click()
    await expect(delDialog).not.toBeVisible({ timeout: 10000 })
  })

  test('BudgetDialog recovers from CONFLICT via reload and retries uncertain 500 with same operationID', async ({ page }) => {
    await gotoAndEnsureAuth(page, '/project/api-keys')
    const suffix = Date.now().toString().slice(-6)
    const keyName = `pw-budget-rec-${suffix}`
    await createApiKeyViaUI(page, keyName)

    await gotoAndEnsureAuth(page, '/project/key-groups')
    await expandUngroupedSection(page)

    const keyRow = page.locator('table table tbody tr').filter({ hasText: keyName })
    await expect(keyRow).toBeVisible({ timeout: 15000 })

    // Open advanced budget dialog via row menu
    await keyRow.getByRole('button', { name: new RegExp(`(高级|Advanced).*${keyName}`) }).click()
    const menu = page.getByRole('menu')
    await expect(menu).toBeVisible()
    await menu.getByRole('menuitem', { name: /高级|Advanced|预算|Budget/i }).click()

    const budgetDialog = page.getByRole('dialog')
    await expect(budgetDialog).toBeVisible({ timeout: 10000 })

    // Enable the daily budget switch (second switch: 0=5h, 1=daily) and set limit 10
    const switches = budgetDialog.getByRole('switch')
    await expect(switches.nth(1)).toBeVisible({ timeout: 10000 })
    await switches.nth(1).click()
    const dailyInput = budgetDialog.locator('input[inputmode="decimal"]').nth(1)
    await dailyInput.fill('10')

    // Intercept:
    // 1st saveKeyBudget -> GraphQL CONFLICT with AH-Request-Id
    // 2nd saveKeyBudget -> HTTP 500 (uncertain) with AH-Request-Id
    // 3rd saveKeyBudget -> pass through to real backend and verify operationID matches 2nd attempt
    let saveAttempt = 0
    const seenOperationIDs: string[] = []
    await page.route('**/admin/graphql', async (route) => {
      const post = route.request().postData() ?? ''
      if (post.includes('saveAPIKeyBudget')) {
        saveAttempt += 1
        try {
          const parsed = JSON.parse(post) as { variables?: { input?: { operationID?: string } } }
          if (parsed.variables?.input?.operationID) {
            seenOperationIDs.push(parsed.variables.input.operationID)
          }
        } catch {
          // ignore
        }
        if (saveAttempt === 1) {
          await route.fulfill({
            status: 200,
            contentType: 'application/json',
            headers: { 'AH-Request-Id': 'pw-req-conflict-1' },
            body: JSON.stringify({
              data: null,
              errors: [
                {
                  message: 'budget changed; reload before saving',
                  extensions: { code: 'CONFLICT' },
                },
              ],
            }),
          })
          return
        }
        if (saveAttempt === 2) {
          await route.fulfill({
            status: 500,
            contentType: 'application/json',
            headers: { 'AH-Request-Id': 'pw-req-uncertain-2' },
            body: JSON.stringify({ error: 'simulated gateway timeout' }),
          })
          return
        }
      }
      await route.continue()
    })

    const saveBudgetBtn = budgetDialog.getByRole('button', { name: /保存|Save/i })
    await saveBudgetBtn.click()

    // 1. Expect stale conflict alert with request ID, disabled Save button, and Reload button
    const alertBox = budgetDialog.getByRole('alert')
    await expect(alertBox).toBeVisible({ timeout: 10000 })
    await expect(alertBox).toContainText('pw-req-conflict-1')
    await expect(saveBudgetBtn).toBeDisabled()

    const reloadBtn = alertBox.getByRole('button', { name: /重新加载|Reload/i })
    await expect(reloadBtn).toBeVisible()
    await reloadBtn.click()
    await expect(alertBox).not.toBeVisible({ timeout: 10000 })

    // 2. Re-apply daily limit after reload; 2nd save triggers HTTP 500 uncertain state
    await switches.nth(1).click()
    await dailyInput.fill('12')
    await saveBudgetBtn.click()

    await expect(alertBox).toBeVisible({ timeout: 10000 })
    await expect(alertBox).toContainText('pw-req-uncertain-2')
    const retrySaveBtn = budgetDialog.getByRole('button', { name: /重试保存|Retry save/i })
    await expect(retrySaveBtn).toBeVisible()

    // 3. Clicking Retry save must replay the exact same operationID and succeed against real backend
    await retrySaveBtn.click()
    await expect(budgetDialog).not.toBeVisible({ timeout: 10000 })

    expect(seenOperationIDs.length).toBe(3)
    // Reload issued a fresh operationID after CONFLICT; retry after 500 reused the frozen operationID
    expect(seenOperationIDs[1]).not.toBe(seenOperationIDs[0])
    expect(seenOperationIDs[2]).toBe(seenOperationIDs[1])

    // Cleanup
    await page.unroute('**/admin/graphql')
    await keyRow.getByRole('button', { name: /删除|Delete/i }).click()
    const delDialog = page.getByRole('alertdialog').or(page.getByRole('dialog'))
    await expect(delDialog).toBeVisible()
    await delDialog.getByRole('button', { name: /永久删除|Permanently delete/i }).click()
    await expect(delDialog).not.toBeVisible({ timeout: 10000 })
  })
})
