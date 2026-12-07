import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import vm from "node:vm";

const source = readFileSync(process.argv[2], "utf8");

function extractFunction(name) {
  const signature = `function ${name}()`;
  const start = source.indexOf(signature);
  assert.notEqual(start, -1, `installed QML has ${name}`);

  let depth = 0;
  let end = -1;
  for (let i = source.indexOf("{", start); i < source.length; i += 1) {
    if (source[i] === "{") depth += 1;
    if (source[i] === "}" && --depth === 0) {
      end = i + 1;
      break;
    }
  }
  assert.notEqual(end, -1, `${name} has a complete function body`);
  return source.slice(start, end);
}

const helper = extractFunction("_applyStartupIconThemeIfReady");
const resolveIconTheme = extractFunction("resolveIconTheme");

assert.match(
  source,
  /function onLoaded\(\)\s*{\s*root\._applyStartupIconThemeIfReady\(\);/,
);
assert.match(
  source,
  /_settingsStage = SettingsData\.Stage\.Ready;\s*_applyStartupIconThemeIfReady\(\);/,
);

function fixture() {
  const state = {
    _startupIconThemeApplied: false,
    _hasLoaded: false,
    _settingsStage: "loading",
    _parseError: false,
    SessionData: { _hasLoaded: false, _parseError: false, isLightMode: false },
    SettingsData: { Stage: { Ready: "ready" } },
    iconThemePerMode: true,
    iconThemeLight: "Papirus-Light",
    iconThemeDark: "Papirus-Dark",
    applications: [],
    resolveIconTheme: undefined,
    applyStoredIconTheme: undefined,
  };
  state.resolveIconTheme = vm.runInNewContext(`(${resolveIconTheme})`, state);
  state.applyStoredIconTheme = () => {
    state.applications.push(state.resolveIconTheme());
  };
  const apply = vm.runInNewContext(`(${helper})`, state);
  return { state, apply };
}

function readySettings(state) {
  state._hasLoaded = true;
  state._settingsStage = "ready";
}
function readySession(state) {
  state.SessionData._hasLoaded = true;
  state.SessionData._parseError = false;
}

{
  const { state, apply } = fixture();
  readySettings(state);
  apply();
  assert.deepEqual(state.applications, [], "settings alone are not enough");
  state.SessionData.isLightMode = true;
  readySession(state);
  apply();
  apply();
  assert.deepEqual(
    state.applications,
    ["Papirus-Light"],
    "settings-first order uses restored light mode exactly once",
  );
}

{
  const { state, apply } = fixture();
  readySession(state);
  apply();
  assert.deepEqual(state.applications, [], "session alone is not enough");
  state.SessionData.isLightMode = true;
  readySettings(state);
  apply();
  apply();
  assert.deepEqual(
    state.applications,
    ["Papirus-Light"],
    "session-first order uses restored light mode exactly once",
  );
}

{
  const { state, apply } = fixture();
  readySettings(state);
  readySession(state);
  state._parseError = true;
  apply();
  assert.deepEqual(state.applications, [], "settings parse errors fail closed");
  state._parseError = false;
  apply();
  assert.deepEqual(
    state.applications,
    ["Papirus-Dark"],
    "settings parse recovery can apply once",
  );
}

{
  const { state, apply } = fixture();
  readySettings(state);
  state.SessionData._hasLoaded = true;
  state.SessionData._parseError = true;
  apply();
  assert.deepEqual(state.applications, [], "session parse errors fail closed");
  readySession(state);
  apply();
  assert.deepEqual(
    state.applications,
    ["Papirus-Dark"],
    "session parse recovery can apply once",
  );
}

{
  const { state, apply } = fixture();
  readySettings(state);
  readySession(state);
  state.iconThemePerMode = false;
  state.iconThemeDark = "System Default";
  apply();
  apply();
  assert.deepEqual(
    state.applications,
    [],
    "System Default never calls the apply function",
  );
  assert.equal(
    state._startupIconThemeApplied,
    true,
    "the System Default decision is one-shot",
  );
}

{
  const { state, apply } = fixture();
  readySession(state);
  state._hasLoaded = true;
  state._settingsStage = "partial";
  apply();
  assert.deepEqual(state.applications, [], "partial settings are not ready");
}

console.log(
  "PASS: production QML helper readiness, recovery, System Default, and one-shot behavior",
);
