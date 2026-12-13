// New project: a name and an icon. Creates the project with its first
// environment in one call, then opens its canvas.
import { useQueryClient } from "@tanstack/react-query";
import { useNavigate } from "@tanstack/react-router";
import { ArrowRight } from "lucide-react";
import { useState, type MouseEvent } from "react";
import { api } from "@/api/api";
import { qk, useProjects } from "@/api/queries";
import type { Icon } from "@/api/types";
import { IconPicker } from "@/panel/IconPicker";
import { focusOnMount } from "@/panel/ops";
import { ResourceIcon } from "@/panel/ResourceIcon";
import { Button } from "@/ui/button";
import { Field, Input } from "@/ui/input";
import { AuthCard, AuthLayout } from "./AuthLayout";
import { FormError, problemOf } from "./fields";

const STARTERS = ["🚀", "🪐", "⚡", "🌿", "🧪", "🛰️", "🐙", "🦊", "🍋", "🧩", "🔮", "🌊"];

export function CreateProjectScreen() {
  const qc = useQueryClient();
  const navigate = useNavigate();
  const { data } = useProjects();
  const [name, setName] = useState("");
  const [icon, setIcon] = useState<Icon>(() => ({ kind: "emoji", value: STARTERS[Math.floor(Math.random() * STARTERS.length)]! }));
  const [error, setError] = useState<{ title: string; detail?: string } | null>(null);
  const [attempt, setAttempt] = useState(0);
  const first = !data?.projects.length;

  const create = async (e: MouseEvent) => {
    e.preventDefault();
    if (!name.trim()) {
      setError({ title: "Name your project", detail: "Usually the product or repository name." });
      setAttempt((n) => n + 1);
      return;
    }
    try {
      const { project, environment } = await api.createProject({ name: name.trim(), icon });
      await qc.invalidateQueries({ queryKey: qk.projects });
      await navigate({ to: "/p/$projectId/e/$envId", params: { projectId: project.id, envId: environment.id } });
    } catch (err) {
      setError(problemOf(err));
      setAttempt((n) => n + 1);
    }
  };

  return (
    <AuthLayout mark={false}>
      <AuthCard>
        <form noValidate className="flex flex-col">
          <h2 className="mb-4 text-base font-medium">{first ? "Your first project" : "New project"}</h2>
          <FormError error={error} attempt={attempt} />
          <div className="flex items-start gap-3">
            <IconPicker value={icon} onChange={(i) => setIcon(i ?? { kind: "emoji", value: "" })}>
              <button
                type="button"
                aria-label="Choose an icon"
                className="grid size-9 shrink-0 place-items-center rounded-sm bg-surface-2 shadow-[0_0_0_1px_var(--color-line)] transition-[scale,background-color] duration-150 ease-out hover:bg-surface-3 active:scale-[0.94]"
              >
                <ResourceIcon icon={icon} size={20} />
              </button>
            </IconPicker>
            <Field className="flex-1">
              <Input
                ref={focusOnMount}
                id="project-name"
                aria-label="Project name"
                className="h-9"
                placeholder="my-app"
                maxLength={64}
                value={name}
                onChange={(e) => setName(e.target.value)}
              />
            </Field>
          </div>
          <div className="mt-1 flex gap-2">
            {!first && (
              <Button variant="ghost" size="lg" onClick={() => window.history.back()}>
                Cancel
              </Button>
            )}
            <Button type="submit" variant="primary" size="lg" iconRight={ArrowRight} className="flex-1" onClick={create}>
              Create project
            </Button>
          </div>
        </form>
      </AuthCard>
    </AuthLayout>
  );
}
