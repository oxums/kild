/** Query keys of the Instances page. */
export const pk = {
  all: ["peers"] as const,
  list: ["peers", "list"] as const,
  origins: ["peers", "origins"] as const,
  alerts: ["peers", "alerts"] as const,
  link: (id: string) => ["peers", "link", id] as const,
  /** What the instance itself said. Not under list: an event about one asks only that one again. */
  asked: (id: string) => ["peers-asked", id] as const,
  doctor: (id: string, me: string) => ["peers-doctor", id, me] as const, // what one person may see is not for the next in this tab
};
