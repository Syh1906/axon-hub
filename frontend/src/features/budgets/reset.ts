import type { BudgetReset, BudgetView, BudgetWindow, ResetChoice } from './data';

export function isSliding(w: BudgetWindow) {
  return w.mode === 'rolling' && !w.recurring;
}

export function alternativeAction(w: BudgetWindow) {
  if (w.period === 'total') return null;
  return w.mode === 'rolling' || w.period === 'five_hour' ? 'restart' : 'skip';
}

export function defaultReset(w: BudgetWindow): ResetChoice {
  return { action: 'clear', keepTemporary: !!w.temporaryUntil };
}

export function resetWindows(view: BudgetView, period?: BudgetWindow['period']) {
  // 停用后仍会记账。高级设置可在重新启用前清零，快捷入口只处理当前已启用的周期。
  return view.windows.filter((w) =>
    period ? w.period === period && Number(w.limit) > 0 : !!view.accountingStartedAt || Number(w.limit) > 0
  );
}

export function resetInput(
  view: BudgetView,
  choices: Partial<Record<BudgetWindow['period'], ResetChoice>>,
  operationID: string
): BudgetReset {
  const options = view.windows.flatMap((w) => {
    const choice = choices[w.period];
    if (!choice) return [];
    return [
      {
        period: w.period,
        mode: w.mode,
        action: choice.action,
        keepTemporary: !!w.temporaryUntil && choice.keepTemporary,
        expectedEnd: isSliding(w) ? null : w.windowEnd,
        temporaryUntil: w.temporaryUntil,
      },
    ];
  });
  return { periods: options.map((o) => o.period), options, operationID, resetCycle: false, revision: view.revision };
}
