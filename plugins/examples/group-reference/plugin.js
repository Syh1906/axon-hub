export function groupReport(batch) {
  return batch.groups.map(group => {
    const reference = group.config && group.config.reference;
    return {
      groupID: group.groupID,
      values: {
        cost: group.unpriced ? null : Number(group.cost),
        reference: typeof reference === 'number' ? reference : null,
        unpriced: group.unpriced,
      },
    };
  });
}
