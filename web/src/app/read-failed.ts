/** A retry with no cached data sets the query back to pending, so isError alone drops the error while it is read again. */
export function readFailed(query: { isFetched: boolean; isSuccess: boolean }) {
  return query.isFetched && !query.isSuccess;
}
