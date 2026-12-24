(async function () {
  const ui = window.axonhub;
  const { locale, context } = await ui.ready();
  const zh = locale.startsWith('zh');
  const text = (cn, en) => zh ? cn : en;
  const get = id => document.getElementById(id);
  const amount = get('amount');
  const save = get('save');
  const status = get('status');
  const cancel = get('cancel');
  const money = new Intl.NumberFormat(zh ? 'zh-CN' : 'en-US', {
    style: 'currency', currency: context.currency,
    minimumFractionDigits: context.currencyDisplayDecimals ?? 2,
    maximumFractionDigits: context.currencyDisplayDecimals ?? 8,
  });
  const messages = {
    missing: text('分组已删除或不可用', 'Group no longer available'),
    conflict: text('配置已变更，请重新预览', 'Changed since preview'),
    invalid: text('配置格式有误', 'Invalid settings'),
    unknown: text('结果待核对', 'Check the saved value'),
    pending: text('尚未提交', 'Not submitted'),
    failed: text('保存失败', 'Save failed'),
    GROUP_PREVIEW_EXPIRED: text('预览已过期，请重新预览', 'Preview expired. Reopen to review.'),
    GROUP_ACTION_CHANGED: text('插件已停用或更新', 'Plugin disabled or updated'),
    GROUP_ACCESS_UNAVAILABLE: text('无法确认分组编辑权限', 'Could not verify group access'),
    FORBIDDEN: text('登录已失效或权限不足', 'Sign in again or check permissions'),
  };
  let rows = [];
  let changes = [];
  get('label').textContent = text('统一设为', 'Set to');
  cancel.textContent = text('取消', 'Cancel');
  cancel.onclick = () => ui.groups.close();
  for (const name of [text('分组', 'Group'), text('当前值', 'Current'), text('调整后', 'After')]) {
    const cell = document.createElement('th');
    cell.textContent = name;
    get('head').append(cell);
  }

  function preview() {
    const next = amount.valueAsNumber;
    changes = [];
    get('rows').replaceChildren();
    for (const row of rows) {
      const current = row.value?.reference;
      const valid = row.status === 'ok' && amount.validity.valid;
      if (valid && next !== current) {
        changes.push({ groupID: row.groupID, version: row.version, value: { reference: next } });
      }
      const tr = get('rows').insertRow();
      tr.insertCell().textContent = row.name || '#' + row.groupID;
      tr.insertCell().textContent = current == null ? '—' : money.format(current);
      tr.insertCell().textContent = row.status === 'ok'
        ? (valid ? money.format(next) : '—')
        : messages[row.error] ?? messages[row.status] ?? messages.failed;
    }
    save.disabled = !changes.length;
    save.textContent = text('保存 ' + changes.length + ' 个分组', 'Save ' + changes.length + ' groups');
  }

  async function load() {
    status.textContent = text('正在读取…', 'Loading…');
    try {
      rows = context.groups;
      status.textContent = text('已选 ' + rows.length + ' 个分组', rows.length + ' groups selected') + ' · ' + context.currency;
      amount.disabled = false;
      if (rows.length === 1) amount.value = rows[0].value?.reference ?? '';
      preview();
    } catch (error) {
      status.textContent = text('读取失败，请关闭后重试。', 'Could not load. Reopen to retry.') + ' ' + error.code;
    }
  }

  amount.oninput = preview;
  save.onclick = async () => {
    amount.disabled = save.disabled = cancel.disabled = true;
    try {
      const result = await ui.groups.save(changes);
      const pending = result.filter(row => row.status !== 'saved' && row.status !== 'unchanged');
      if (!pending.length) return ui.groups.close();
      const names = new Map(rows.map(row => [row.groupID, row.name]));
      rows = pending.map(row => ({ ...row, name: names.get(row.groupID) }));
      preview();
      status.textContent = text('已保存 ' + (result.length - pending.length) + ' 组。请关闭后重新核对以下分组。', 'Saved ' + (result.length - pending.length) + ' groups. Reopen to review these groups.');
      cancel.textContent = text('关闭', 'Close');
    } catch (error) {
      status.textContent = text('结果待核对，请重新打开查看。', 'Reopen to check the results.') + ' ' + error.code;
    } finally {
      cancel.disabled = false;
    }
  };
  await load();
})();
