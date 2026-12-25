/**
 * Copies the text an element shows. The clipboard API is there on HTTPS only and Silo is mostly read over plain HTTP, so
 * the old command is the second way. When neither works the text stays selected, for the reader to copy.
 */
export async function copyText(from: HTMLElement): Promise<boolean> {
  try {
    await navigator.clipboard.writeText(from.textContent ?? "");
    return true;
  } catch {
    const pick = getSelection();
    pick?.selectAllChildren(from);
    try {
      const done = document.execCommand("copy");
      if (done) pick?.removeAllRanges();
      return done;
    } catch {
      return false;
    }
  }
}
