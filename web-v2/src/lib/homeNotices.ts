// Texts on Home and the Usage page that depend on the state of the account.

// usageNoneYet is the text when there never was an event. Without a meter it
// says to make one, because events name a meter. With one it says how events
// are sent. meterCount is null until the meters have loaded, and then there is
// no button.
export function usageNoneYet(meterCount: number | null): { description: string; setUpMeter: boolean } {
  return meterCount === 0
    ? { description: 'Send usage from your app through the API. Each event names a meter, so create one first.', setUpMeter: true }
    : { description: 'Send usage from your app through the API. Each event names one of your meters.', setUpMeter: false }
}

// setupChecklistState says what to show of the setup list. The list, and its
// row in the sidebar, are shown while a step is left and it is not hidden. The
// account menu offers to show it only if that would bring it back: if it is
// hidden and a step is left. While loaded is false, the menu offers nothing.
export function setupChecklistState(
  hidden: boolean, loaded: boolean, complete: number, total: number,
): { showPill: boolean; offerShowAgain: boolean } {
  const stepsLeft = loaded && complete < total
  return { showPill: !hidden && stepsLeft, offerShowAgain: hidden && stepsLeft }
}
