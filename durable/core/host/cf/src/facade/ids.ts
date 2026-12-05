// Ports packages/durable/src/ids.ts: ID/seq brands and identity validation at entry points and read boundaries.
import { StorageRequestError } from "../errors.ts"

export function idFromNumber<I = number>(value: number): I { return value as unknown as I }
export function seqFromNumber<S = number>(value: number): S { return value as unknown as S }

export type Identity = "Task kind" | "Request ID" | "Document kind" | "Document key"

export function identityProblem(what: Identity, value: string): string | undefined {
  if (value === "" && (what === "Request ID" || what === "Document key")) return `${what} must not be empty`
  if (!value.isWellFormed() || value.includes("\0")) {
    return `${what} ${JSON.stringify(value)} contains a lone surrogate or NUL`
  }
  return undefined
}

export function checkIdentity(what: Identity, value: string): void {
  const problem = identityProblem(what, value)
  if (problem !== undefined) throw new TypeError(problem)
}

export function checkReadIdentity(what: Identity, value: string | undefined): void {
  if (value === undefined) return
  const problem = identityProblem(what, value)
  if (problem !== undefined) throw new StorageRequestError(problem)
}
