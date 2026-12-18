// Where a setting's value comes from, as the small chip beside its control
// shows it (setting rows, and cards that edit settings in place).
export const sourceStyle = {
  default: "text-fg-faint",
  instance: "bg-cpu/12 text-cpu",
  you: "bg-accent/15 text-accent",
  workspace: "bg-ram/12 text-ram",
  project: "bg-ram/12 text-ram",
  environment: "bg-ram/12 text-ram",
} as const;
export const sourceTip = { default: "Kild's default", instance: "Set for the whole instance", you: "Your setting", workspace: "Set for this workspace", project: "Set for this project", environment: "Set for this environment" } as const;
