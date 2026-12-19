import { afterEach, describe, expect, it, vi } from "vitest"
import { copyText } from "./clipboard"

function stubClipboard(value: unknown) {
  Object.defineProperty(navigator, "clipboard", { value, configurable: true })
}

function stubExecCommand(fn: (cmd: string) => boolean) {
  Object.defineProperty(document, "execCommand", { value: vi.fn(fn), configurable: true })
}

describe("copyText", () => {
  afterEach(() => {
    vi.restoreAllMocks()
    Reflect.deleteProperty(navigator, "clipboard")
    Reflect.deleteProperty(document, "execCommand")
  })

  it("uses the async clipboard API when available", async () => {
    const writeText = vi.fn().mockResolvedValue(undefined)
    stubClipboard({ writeText })
    expect(await copyText("hello")).toBe(true)
    expect(writeText).toHaveBeenCalledWith("hello")
  })

  it("falls back to execCommand when navigator.clipboard is missing", async () => {
    stubClipboard(undefined)
    let copied = ""
    stubExecCommand((cmd) => {
      copied = (document.querySelector("textarea") as HTMLTextAreaElement | null)?.value ?? ""
      return cmd === "copy"
    })
    expect(await copyText("plain http")).toBe(true)
    expect(copied).toBe("plain http")
    expect(document.querySelector("textarea")).toBeNull()
  })

  it("falls back to execCommand when the async clipboard rejects", async () => {
    stubClipboard({ writeText: vi.fn().mockRejectedValue(new Error("denied")) })
    const exec = vi.fn().mockReturnValue(true)
    Object.defineProperty(document, "execCommand", { value: exec, configurable: true })
    expect(await copyText("retry")).toBe(true)
    expect(exec).toHaveBeenCalledWith("copy")
  })

  it("returns false when both paths fail", async () => {
    stubClipboard(undefined)
    stubExecCommand(() => false)
    expect(await copyText("nope")).toBe(false)
  })
})
