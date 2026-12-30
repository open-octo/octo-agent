// copyText writes text to the clipboard, falling back to the legacy
// execCommand('copy') path when navigator.clipboard is unavailable — plain-HTTP
// LAN serves are not secure contexts, so navigator.clipboard does not exist
// there — or when the async clipboard API rejects. Returns whether the copy
// succeeded.
export async function copyText(text: string): Promise<boolean> {
  const clip = typeof navigator !== "undefined" ? navigator.clipboard : undefined
  if (clip?.writeText) {
    try {
      await clip.writeText(text)
      return true
    } catch {
      // fall through to the legacy path
    }
  }
  return legacyCopy(text)
}

function legacyCopy(text: string): boolean {
  if (typeof document === "undefined" || !document.body) return false
  const ta = document.createElement("textarea")
  ta.value = text
  ta.setAttribute("readonly", "")
  ta.style.position = "fixed"
  ta.style.top = "-9999px"
  ta.style.opacity = "0"
  const active = document.activeElement as HTMLElement | null
  document.body.appendChild(ta)
  ta.select()
  let ok = false
  try {
    ok = document.execCommand("copy")
  } catch {
    ok = false
  }
  ta.remove()
  active?.focus?.()
  return ok
}
