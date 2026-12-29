// The JSON of core/api/ops_issues.go, from the generated API client.
import type { Hint, IssuePage, IssueView } from "@/gen/api/types.gen";

export type {
  DeploymentIssues,
  IssueBreadcrumb,
  IssueChange,
  IssueChart,
  IssueCounts,
  IssueDeployment,
  IssueDetail,
  IssueEvent,
  IssueEventPage,
  IssueException,
  IssueFrame,
  IssueKeyChange,
  IssueKeyCounts,
  IssueKeyView,
  IssuePage,
  IssuePerson,
  IssueProblem,
  IssueReport,
  IssueTrace,
  IssueView,
  SourceMap,
  SourceMapsView,
} from "@/gen/api/types.gen";
export type IssueHint = Hint;
export type IssueStatus = IssueView["status"];
/** Who reported it: the logs, only SDKs, or the one entry for what is not the site's fault. */
export type IssueKind = "log" | "sdk" | "noise";
/** Is part of a page of errors and of what a deployment brought. */
export type IssueHealth = Pick<IssuePage, "enabled" | "offBy" | "dropped" | "problem">;
