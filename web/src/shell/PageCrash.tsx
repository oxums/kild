// What stands in for a page that crashed or didn't load. The router puts it in
// the page's place (defaultErrorComponent), so the bar above and every other page
// keep working. Reloading keeps the address and with it an open panel that may be
// what broke; "/" opens the last project without one.
import { Link, type ErrorComponentProps } from "@tanstack/react-router";
import { RotateCw, TriangleAlert } from "lucide-react";
import { ApiError } from "@/api/api";
import { CopyButton } from "@/panel/CopyButton";
import { Button, buttonVariants } from "@/ui/button";
import { EmptyState } from "@/ui/empty-state";

export function PageCrash({ error }: ErrorComponentProps) {
  const api = error instanceof ApiError; // the server or the connection: it says itself what is wrong
  return (
    <div role="alert" className="grid h-full place-items-center">
      <EmptyState
        icon={TriangleAlert}
        title={api ? error.message : "This page stopped working"}
        body={
          api ? (
            error.detail
          ) : (
            <>
              Something in the dashboard broke while showing it. Your services keep running, and staged changes are kept. Reload the page. If it breaks again, go to your project, which closes what was open here.
              <span className="mt-2 block font-mono text-2xs [overflow-wrap:anywhere] text-fg-subtle">{String(error)}</span>
            </>
          )
        }
        action={
          <div className="flex flex-wrap items-center justify-center gap-2">
            <Button variant="primary" icon={RotateCw} onClick={() => location.reload()}>
              Reload
            </Button>
            <Link to="/" className={buttonVariants()}>
              Go to your project
            </Link>
            {!api && <CopyButton label="Copy details" what="error details" text={`${location.pathname}\n${String(error)}\n${(error instanceof Error && error.stack) || ""}`} />}
          </div>
        }
      />
    </div>
  );
}
