/** Another instance in a new tab. It learns neither this page's address nor gets a handle on it. */
export const openThere = (url: string) => void window.open(url, "_blank", "noopener,noreferrer");
