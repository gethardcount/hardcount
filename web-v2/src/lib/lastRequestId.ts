// The ID of the last request, for "Report an issue". It goes into the text of
// the GitHub issue, so that the request can be found in the logs. Reloading the
// page clears it.
let lastRequestId = ''

export function setLastRequestId(id: string): void {
  if (id) lastRequestId = id
}

export function getLastRequestId(): string {
  return lastRequestId
}
