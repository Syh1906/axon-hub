import type { QueryClient } from '@tanstack/react-query';

// Refresh current labels after channel edits. The server reuses its usage
// aggregate cache; unrelated leaderboard dimensions stay untouched.
export function invalidateChannelIdentityQueries(queryClient: QueryClient) {
  return queryClient.invalidateQueries({
    predicate: ({ meta, queryKey }) => meta?.channelLeaderboard === true ||
      (queryKey[0] === 'consumption' && queryKey[1] === 'days' && queryKey[2] === 'leaderboard' && queryKey[3] === 'CHANNEL'),
  });
}
