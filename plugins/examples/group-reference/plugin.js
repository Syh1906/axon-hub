export function groupReport(batch) {
  return batch.groups.map(group => {
    const reference = group.config && group.config.reference;
    const values = { reference: typeof reference === 'number' ? reference : null };
    if (batch.slot !== 'key-group.columns') {
      values.cost = group.unpriced ? null : Number(group.cost);
      values.unpriced = group.unpriced;
    }
    return { groupID: group.groupID, values };
  });
}
