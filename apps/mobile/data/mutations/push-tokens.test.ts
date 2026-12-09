// @vitest-environment node
import { beforeEach, describe, expect, it, vi } from "vitest";

const state = vi.hoisted(() => ({
  stored: new Map<string, string>(),
  epoch: 1,
}));

const apiMock = vi.hoisted(() => ({
  getToken: vi.fn<() => string | null>(() => "token-a"),
  setToken: vi.fn(),
  getMe: vi.fn(),
  sendCode: vi.fn(),
  verifyCode: vi.fn(),
  registerPushToken: vi.fn(async () => ({})),
  deletePushToken: vi.fn(async () => undefined),
}));

vi.mock("expo-secure-store", () => ({
  getItemAsync: vi.fn(async (key: string) => state.stored.get(key) ?? null),
  setItemAsync: vi.fn(async (key: string, value: string) => {
    state.stored.set(key, value);
  }),
  deleteItemAsync: vi.fn(async (key: string) => {
    state.stored.delete(key);
  }),
}));

vi.mock("@/data/api", () => ({
  api: apiMock,
  ApiError: class ApiError extends Error {
    status: number;
    constructor(message: string, status: number) {
      super(message);
      this.status = status;
    }
  },
}));

vi.mock("@/data/session-epoch", () => ({
  currentSessionEpoch: vi.fn(() => state.epoch),
  sessionEpochChanged: vi.fn((atStart: number) => state.epoch !== atStart),
  invalidateSessionEpoch: vi.fn(() => {
    state.epoch += 1;
  }),
}));

vi.mock("@/data/local-auth", () => ({ localAuthToken: null }));
vi.mock("@/data/secure-storage", () => ({
  getToken: vi.fn(async () => "token-a"),
  setToken: vi.fn(async () => undefined),
  clearToken: vi.fn(async () => undefined),
}));
vi.mock("@/data/workspace-store", () => ({
  useWorkspaceStore: { getState: () => ({ restoreSlug: vi.fn(async () => null) }) },
}));

import { setBeforeLogoutHandler, useAuthStore } from "@/data/auth-store";
import {
  registerDevicePushToken,
  resetPushTokenStateForTest,
  unregisterStoredPushToken,
} from "./push-tokens";

describe("push token lifecycle & logout cleanup", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    state.stored.clear();
    state.epoch = 1;
    apiMock.getToken.mockReturnValue("token-a");
    resetPushTokenStateForTest();
    setBeforeLogoutHandler(null);
  });

  it("skips duplicate uploads for identical fingerprint and re-uploads on account switch", async () => {
    const first = await registerDevicePushToken({
      userId: "user-1",
      token: "apns-1",
      bundleId: "com.xiayue.multica.staging",
      environment: "production",
    });
    expect(first).toBe(true);
    expect(apiMock.registerPushToken).toHaveBeenCalledTimes(1);

    const repeat = await registerDevicePushToken({
      userId: "user-1",
      token: "apns-1",
      bundleId: "com.xiayue.multica.staging",
      environment: "production",
    });
    expect(repeat).toBe(false);
    expect(apiMock.registerPushToken).toHaveBeenCalledTimes(1);

    // Same device token under a different user must re-register so the server reassigns ownership.
    const switchedUser = await registerDevicePushToken({
      userId: "user-2",
      token: "apns-1",
      bundleId: "com.xiayue.multica.staging",
      environment: "production",
    });
    expect(switchedUser).toBe(true);
    expect(apiMock.registerPushToken).toHaveBeenCalledTimes(2);
  });

  it("does not persist fingerprint when registration fails or session tears down mid-flight", async () => {
    apiMock.registerPushToken.mockRejectedValueOnce(new Error("offline"));
    expect(
      await registerDevicePushToken({
        userId: "user-1",
        token: "apns-1",
        bundleId: "com.xiayue.multica.staging",
        environment: "production",
      }),
    ).toBe(false);
    expect(state.stored.size).toBe(0);

    apiMock.registerPushToken.mockImplementationOnce(async () => {
      state.epoch += 1;
      return {};
    });
    expect(
      await registerDevicePushToken({
        userId: "user-1",
        token: "apns-1",
        bundleId: "com.xiayue.multica.staging",
        environment: "production",
      }),
    ).toBe(false);
    expect(state.stored.size).toBe(0);
  });

  it("deletes stored push token on logout/401 teardown while preserving bearer header", async () => {
    await registerDevicePushToken({
      userId: "user-1",
      token: "apns-1",
      bundleId: "com.xiayue.multica.staging",
      environment: "production",
    });

    setBeforeLogoutHandler((authToken) => unregisterStoredPushToken({ authToken }));
    await useAuthStore.getState().logout();

    await vi.waitFor(() => {
      expect(apiMock.deletePushToken).toHaveBeenCalledWith(
        {
          token: "apns-1",
          bundle_id: "com.xiayue.multica.staging",
        },
        {
          authToken: "token-a",
          skipUnauthorizedHandler: true,
        },
      );
      expect(state.stored.size).toBe(0);
    });

    // Re-logging in with the same user and token must register again.
    expect(
      await registerDevicePushToken({
        userId: "user-1",
        token: "apns-1",
        bundleId: "com.xiayue.multica.staging",
        environment: "production",
      }),
    ).toBe(true);
  });
});
