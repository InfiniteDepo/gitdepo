// The version of a pull request the page's title editor sends with a change (#654): a change of the page's own, such
// as a description edit or a task checkbox, gives the next one back, so the next change isn't refused as outdated.
export function updatePullVersion(version) {
  if (version === undefined) return;
  document.querySelector('#issue-title-editor')?.setAttribute('data-version', String(version));
}
