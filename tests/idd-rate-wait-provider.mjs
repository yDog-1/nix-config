// Fixture only: neither this provider nor its alternate uses the network.
import { createAssistantMessageEventStream } from "@earendil-works/pi-ai";

export default function (pi) {
  for (const provider of ["rate-fixture", "alternate-fixture"]) {
    pi.registerProvider(provider, {
      baseUrl: "http://unused.invalid",
      apiKey: "fixture",
      api: "openai-completions",
      models: ["fixed", "alternate"].map((id) => ({
        id,
        name: id,
        reasoning: false,
        input: ["text"],
        cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
        contextWindow: 4096,
        maxTokens: 256,
      })),
      streamSimple(model, context, options) {
        const stream = createAssistantMessageEventStream();
        const revoked = context.messages.at(-1).content[0].text === "revoked";
        const status = revoked ? 401 : 429;
        const headers = revoked ? {} : { "retry-after": "120" };
        void (async () => {
          await options.onResponse?.({ status, headers }, model);
          process.stderr.write(`dispatch ${model.provider}/${model.id}\n`);
          stream.push({
            type: "error",
            reason: "error",
            error: {
              role: "assistant",
              content: [],
              api: model.api,
              provider: model.provider,
              model: model.id,
              usage: {
                input: 0,
                output: 0,
                cacheRead: 0,
                cacheWrite: 0,
                totalTokens: 0,
                cost: {
                  input: 0,
                  output: 0,
                  cacheRead: 0,
                  cacheWrite: 0,
                  total: 0,
                },
              },
              stopReason: "error",
              errorMessage: revoked
                ? "401 Authentication revoked"
                : "429 Too Many Requests",
              timestamp: 0,
            },
          });
          stream.end();
        })();
        return stream;
      },
    });
  }
  // Prove Retry-After reaches the CLI's extension hook, not just the fixture.
  pi.on("after_provider_response", (event) => {
    process.stderr.write(
      `response ${event.status} ${event.headers["retry-after"] ?? "-"}\n`,
    );
  });
}
