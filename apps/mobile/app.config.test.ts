// @vitest-environment node
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { createRequire } from "node:module";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ConfigContext } from "expo/config";
import createConfig from "./app.config";

afterEach(() => vi.unstubAllEnvs());

describe("iOS scene lifecycle configuration", () => {
  it("resolves native presenters from the foregrounded scene", () => {
    const requireFromTest = createRequire(import.meta.url);
    const requireFromExpo = createRequire(requireFromTest.resolve("expo/package.json"));
    const modulesCoreRoot = dirname(
      requireFromExpo.resolve("expo-modules-core/package.json"),
    );
    const utilities = readFileSync(
      join(modulesCoreRoot, "ios", "Utilities", "Utilities.swift"),
      "utf8",
    );

    expect(utilities).toContain("return SceneGeometry.keyWindow()");
    expect(utilities).not.toContain(
      "UIApplication.shared.keyWindow?.rootViewController",
    );
  });

  it.each([
    [undefined, "Multica (Dev)", "ai.multica.mobile.dev"],
    ["development", "Multica (Dev)", "ai.multica.mobile.dev"],
    ["staging", "Multica (Staging)", "ai.multica.mobile.staging"],
    ["production", "Multica", "ai.multica.mobile"],
  ])("enables scene support for %s without changing app identity", (env, name, bundleIdentifier) => {
    vi.stubEnv("APP_ENV", env);
    vi.stubEnv("EXPO_BUNDLE_IDENTIFIER_DEV", undefined);
    vi.stubEnv("EXPO_BUNDLE_IDENTIFIER_STAGING", undefined);
    vi.stubEnv("EXPO_BUNDLE_IDENTIFIER_PROD", undefined);
    const config = createConfig({ config: {} } as ConfigContext);

    expect(config.name).toBe(name);
    expect(config.ios?.bundleIdentifier).toBe(bundleIdentifier);
    expect(config.scheme).toBe("multica");
    expect(config.plugins).toContainEqual([
      "expo-build-properties",
      { ios: { buildReactNativeFromSource: true, enableSceneSupport: true } },
    ]);
  });

  it.each([
    ["development", "com.example.multica.dev"],
    ["staging", "com.xiayue.multica.staging"],
    ["production", "com.xiayue.multica"],
  ])("preserves signing overrides for %s", (env, bundleIdentifier) => {
    vi.stubEnv("APP_ENV", env);
    vi.stubEnv("EXPO_BUNDLE_IDENTIFIER_DEV", "com.example.multica.dev");
    vi.stubEnv("EXPO_BUNDLE_IDENTIFIER_STAGING", "com.xiayue.multica.staging");
    vi.stubEnv("EXPO_BUNDLE_IDENTIFIER_PROD", "com.xiayue.multica");
    vi.stubEnv("EXPO_APPLE_TEAM_ID", "CYVBAW2826");

    const config = createConfig({ config: {} } as ConfigContext);
    expect(config.ios).toMatchObject({ bundleIdentifier, appleTeamId: "CYVBAW2826" });
    expect(config.scheme).toBe("multica");
  });

  it.each([
    [undefined, "development"],
    ["development", "development"],
    ["staging", "production"],
    ["production", "production"],
  ])("configures aps-environment and expo-notifications for APP_ENV=%s", (env, expectedAps) => {
    vi.stubEnv("APP_ENV", env);
    vi.stubEnv("EXPO_APS_ENVIRONMENT", undefined);

    const config = createConfig({ config: {} } as ConfigContext);
    expect(config.ios?.entitlements).toEqual({ "aps-environment": expectedAps });
    expect(config.plugins).toContainEqual([
      "expo-notifications",
      { mode: expectedAps },
    ]);
  });

  it("allows EXPO_APS_ENVIRONMENT to explicitly override aps-environment", () => {
    vi.stubEnv("APP_ENV", "staging");
    vi.stubEnv("EXPO_APS_ENVIRONMENT", "development");

    const config = createConfig({ config: {} } as ConfigContext);
    expect(config.ios?.entitlements).toEqual({ "aps-environment": "development" });
    expect(config.plugins).toContainEqual([
      "expo-notifications",
      { mode: "development" },
    ]);
  });

  it("rejects invalid EXPO_APS_ENVIRONMENT values", () => {
    vi.stubEnv("APP_ENV", "staging");
    vi.stubEnv("EXPO_APS_ENVIRONMENT", "sandbox");

    expect(() => createConfig({ config: {} } as ConfigContext)).toThrow(
      /EXPO_APS_ENVIRONMENT/,
    );
  });
});
