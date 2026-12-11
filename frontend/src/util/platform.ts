const platform = window.navigator.platform.toUpperCase();

export const isMac = platform.includes("MAC");
export const isWindows = platform.includes("WIN");
