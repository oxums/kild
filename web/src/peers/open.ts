/** The one place that says how "Open" gets a person into another instance. Every link and menu asks here:
 *  signing in through a main instance (docs/36, D388) will change what this returns, and nothing else. */
export const hrefThere = (url: string) => url;

/** Another instance in a new tab. It learns neither this page's address nor gets a handle on it. */
export const openThere = (url: string) => void window.open(hrefThere(url), "_blank", "noopener,noreferrer");
