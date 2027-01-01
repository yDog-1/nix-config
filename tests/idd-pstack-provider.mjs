// Test-only in-process provider. No sockets, auth lookup or model calls.
import {
  createAssistantMessageEventStream,
  getCurrentSystemPrompt,
} from "@earendil-works/pi-ai";

export default function (pi) {
  pi.registerProvider("fixture", {
    baseUrl: "http://unused.invalid",
    apiKey: "fixture",
    api: "openai-completions",
    models: [
      {
        id: "fixed",
        name: "fixed",
        reasoning: false,
        input: ["text"],
        cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
        contextWindow: 4096,
        maxTokens: 256,
      },
    ],
    streamSimple(model, context, options) {
      const stream = createAssistantMessageEventStream();
      const text = getCurrentSystemPrompt(context.messages);
      const answer = {
        role: "assistant",
        content: [{ type: "text", text }],
        api: model.api,
        provider: model.provider,
        model: model.id,
        usage: {
          input: 0,
          output: 0,
          cacheRead: 0,
          cacheWrite: 0,
          totalTokens: 0,
          cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 },
        },
        stopReason: "stop",
        timestamp: 0,
      };
      if (
        JSON.stringify(context.messages.at(-1)).includes(
          "fixture lifecycle hold",
        )
      ) {
        const timer = setInterval(() => {}, 10000);
        options.signal.addEventListener(
          "abort",
          () => {
            clearInterval(timer);
            const aborted = {
              ...answer,
              content: [],
              stopReason: "aborted",
              errorMessage: "fixture cancelled",
            };
            stream.push({ type: "error", reason: "aborted", error: aborted });
            stream.end();
          },
          { once: true },
        );
        process.stderr.write("fixture reached provider\n");
      } else {
        stream.push({ type: "start", partial: { ...answer, content: [] } });
        stream.push({ type: "text_start", contentIndex: 0, partial: answer });
        stream.push({
          type: "text_delta",
          contentIndex: 0,
          delta: text,
          partial: answer,
        });
        stream.push({
          type: "text_end",
          contentIndex: 0,
          content: text,
          partial: answer,
        });
        stream.push({ type: "done", reason: "stop", message: answer });
        stream.end();
      }
      return stream;
    },
  });
}
