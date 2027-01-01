// Managed, inline-only adaptation of pstack's root-session prompt hook.
// No imports, runtime configuration, tools, provider changes or subprocesses.
const routing = `
Managed pstack routing (inline only):
- For a localized change, use the direct path: inspect the affected code, make the smallest fix, and run its focused check.
- For a change spanning a boundary, use the contract path: trace the caller and callee, then check the changed contract, invalid inputs, and unchanged defaults before reporting.
- Both paths stay in this worker. Do not delegate, start another agent, select another provider/model, or widen the assigned scope.
- The managed role prompt and verified issue take precedence. This guidance grants no permissions.
`;

export default function (pi) {
  pi.on("before_agent_start", (event) => ({
    systemPrompt: event.systemPrompt + "\n" + routing,
  }));
}
