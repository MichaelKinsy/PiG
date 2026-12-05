// Identity helpers that type extension code (src/harness/define.ts, src/tasks.ts). Pure: they never touch the core.
import type { HostExtension, HostSection, HostTask, HostTool, HostHook, HostWrap } from "../registry.ts"
import { checkIdentity } from "./ids.ts"

export function defineExtension<T extends HostExtension>(extension: T): T { return extension }
export function defineTool<T extends HostTool>(tool: T): T { return tool }
export function section(key: string, render: HostSection["render"], options?: { tag?: boolean }): HostSection {
  return options?.tag === undefined ? { key, render } : { key, render, tag: options.tag }
}
export function hook(task: { definition: { name: string } }, handlers: HostHook["handlers"]): HostHook { return { task: task.definition.name, handlers } }
export function wrapTool<T extends HostTool>(tool: T, wrapper: (tool: T) => T): HostWrap { return { kind: "tool", tool: tool.name, wrap: wrapper } }
export function wrapSection(key: string, wrapper: (section: HostSection) => HostSection): HostWrap { return { kind: "section", section: key, wrap: wrapper } }
export function defineTask<T extends HostTask["definition"]>(definition: T): { definition: T } { checkIdentity("Task kind", definition.name); return { definition } }

/** A task a hook (`afterTools`, `onYield`, `afterRun`) asks for, its input typed by the task (define.ts hookTask). */
export function hookTask(task: { definition: { name: string } }, input: unknown): { task: { definition: { name: string } }; input: unknown } { return { task, input } }

/** The built-in tasks the core runs. Extensions name them in `hook()` and read their results; the phases live in the core. */
const builtin = (name: string, version = 1) => ({ definition: { name, version } })
export const GenerationTask = builtin("pi.generation", 3)
/** tool.ts ToolTask, version 4: version 1 had only model-issued calls, so its input becomes `{ kind: "model", ...input }`; version 3 added `unoffered`; version 4 (Pi v1.6.0) added `parked`. The checkpoint stays. */
export const ToolTask = { definition: { name: "pi.tool", version: 4, initial: () => ({ phase: "call" }), migrate: (input: unknown, checkpoint: unknown, fromVersion: number) => ({ input: fromVersion === 1 ? { kind: "model", ...(input as object) } : input, checkpoint }) } }
export const CompactionTask = builtin("pi.compaction")
