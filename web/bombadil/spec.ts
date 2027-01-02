// Everything Bombadil holds the web app to. How to read and write one: docs/14-dev-release.md, "Bombadil".
export { noUncaughtExceptions, noUnhandledPromiseRejections, noConsoleErrors } from "@antithesishq/bombadil/browser/defaults/properties";
export {
  backAndForward,
  cancelChangesNothing,
  contentStays,
  dangerAsks,
  errorsExplain,
  escOnlyCloses,
  focusShows,
  loadingEnds,
  noBrokenText,
  noSecretShown,
  nothingJumps,
  nothingLostUnasked,
  ourMenuOnly,
  sameViewAgain,
  textReadable,
  typedTextStays,
} from "./everywhere.ts";
export { canvasAgrees, discardRestores, exportDraws, menuOpens, undoPutsBack } from "./canvas.ts";
export { runtimeLogsShow } from "./deployments.ts";
export { all } from "./actions.ts";
