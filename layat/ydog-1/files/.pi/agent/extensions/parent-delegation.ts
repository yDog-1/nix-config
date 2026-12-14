import type { ExtensionAPI } from "@earendil-works/pi-coding-agent";

export default function (pi: ExtensionAPI) {
  if (process.env.PI_SUBAGENT_PARENT_SESSION !== undefined) return;

  pi.on("before_agent_start", (event) => {
    event.systemPromptOptions.sections["parent-delegation"] =
      "単純な作業を除き、独立した調査・実装・レビューはサブエージェントに並列で委任する。親は目標と受け入れ条件を定め、作業を監督・統合し、差分をレビューして必要な検証を実行する。";
  });
}
