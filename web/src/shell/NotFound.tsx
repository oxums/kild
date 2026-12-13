import { Link } from "@tanstack/react-router";
import { Compass } from "lucide-react";
import { EmptyState } from "@/ui/empty-state";

export function NotFound() {
  return (
    <div className="grid h-full place-items-center">
      <EmptyState
        icon={Compass}
        title="Nothing lives at this address"
        body="The link may be old, or the project was removed."
        action={
          <Link to="/" className="text-accent hover:underline">
            Go to your last project
          </Link>
        }
      />
    </div>
  );
}
