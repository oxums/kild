// The JSON of core/api/ops_issues.go, from the generated API client.
import type { Hint, IssuePage, IssueView } from "@/gen/api/types.gen";

export type {
  DeploymentIssues,
  IssueChange,
  IssueChart,
  IssueCounts,
  IssueDeployment,
  IssueDetail,
  IssueEvent,
  IssueEventPage,
  IssueException,
  IssueFrame,
  IssuePage,
  IssuePerson,
  IssueProblem,
  IssueTrace,
  IssueView,
} from "@/gen/api/types.gen";
export type IssueHint = Hint;
export type IssueStatus = IssueView["status"];
/** Is part of a page of errors and of what a deployment brought. */
export type IssueHealth = Pick<IssuePage, "enabled" | "offBy" | "dropped" | "problem">;
