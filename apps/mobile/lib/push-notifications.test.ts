// @vitest-environment node
import { beforeEach, describe, expect, it, vi } from "vitest";

const state = vi.hoisted(() => ({
  platformOS: "ios" as "ios" | "android" | "web",
  isDevice: true,
  expoConfig: {
    ios: {
      bundleIdentifier: "com.xiayue.multica.staging",
      entitlements: {
        "aps-environment": "production",
      },
    },
    extra: {
      APP_ENV: "staging",
    },
  } as Record<string, unknown>,
  stored: new Map<string, string>(),
  canDismiss: false,
  notificationHandler: null as
    | ((n: unknown) => Promise<{
        shouldShowBanner: boolean;
        shouldShowList: boolean;
        shouldPlaySound: boolean;
        shouldSetBadge: boolean;
      }>)
    | null,
  tokenListener: null as ((token: { type: string; data: unknown }) => void) | null,
}));

const apiMock = vi.hoisted(() => ({
  getToken: vi.fn<() => string | null>(() => "bearer-token-1"),
  registerPushToken: vi.fn(async () => ({})),
  deletePushToken: vi.fn(async () => undefined),
}));

const notificationsMock = vi.hoisted(() => ({
  DEFAULT_ACTION_IDENTIFIER: "expo.modules.notifications.actions.DEFAULT",
  IosAuthorizationStatus: {
    NOT_DETERMINED: 0,
    DENIED: 1,
    AUTHORIZED: 2,
    PROVISIONAL: 3,
    EPHEMERAL: 4,
  },
  setNotificationHandler: vi.fn((handler: { handleNotification: typeof state.notificationHandler }) => {
    state.notificationHandler = handler?.handleNotification ?? null;
  }),
  getPermissionsAsync: vi.fn(),
  requestPermissionsAsync: vi.fn(),
  getDevicePushTokenAsync: vi.fn(),
  addPushTokenListener: vi.fn((cb: NonNullable<typeof state.tokenListener>) => {
    state.tokenListener = cb;
    return { remove: vi.fn() };
  }),
}));

const routerMock = vi.hoisted(() => ({
  canDismiss: vi.fn(() => state.canDismiss),
  dismissAll: vi.fn(),
  replace: vi.fn(),
  push: vi.fn(),
  navigate: vi.fn(),
}));

vi.mock("react-native", () => ({
  Platform: {
    get OS() {
      return state.platformOS;
    },
  },
}));

vi.mock("expo-constants", () => ({
  default: {
    get expoConfig() {
      return state.expoConfig;
    },
  },
}));

vi.mock("expo-device", () => ({
  get isDevice() {
    return state.isDevice;
  },
}));

vi.mock("expo-notifications", () => notificationsMock);
vi.mock("expo-router", () => ({ router: routerMock }));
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

import { resetPushTokenStateForTest } from "@/data/mutations/push-tokens";
import {
  buildNotificationNavigationAction,
  configureForegroundNotificationHandler,
  enqueueNotificationResponse,
  parsePushNotificationPayload,
  registerActiveNotificationTarget,
  resetPushNotificationsForTest,
  resolveIosPushConfig,
  shouldSuppressForegroundNotification,
  subscribeToPushTokenUpdates,
  syncPushNotificationRegistration,
  toBackendPushEnvironment,
  usePushNavigationStore,
} from "./push-notifications";

describe("parsePushNotificationPayload", () => {
  it("parses inbox payloads with optional comment highlight", () => {
    expect(
      parsePushNotificationPayload({
        type: "inbox",
        workspace_slug: "acme",
        issue_id: "issue-1",
        inbox_item_id: "inbox-1",
        comment_id: "comment-9",
      }),
    ).toEqual({
      type: "inbox",
      workspaceSlug: "acme",
      issueId: "issue-1",
      inboxItemId: "inbox-1",
      commentId: "comment-9",
    });
  });

  it("parses chat_done payloads with required session id", () => {
    expect(
      parsePushNotificationPayload({
        type: "chat_done",
        workspace_slug: "acme",
        chat_session_id: "chat-42",
        task_id: "task-7",
      }),
    ).toEqual({
      type: "chat_done",
      workspaceSlug: "acme",
      chatSessionId: "chat-42",
      taskId: "task-7",
    });
  });

  it.each([
    null,
    undefined,
    "inbox",
    [],
    {},
    { type: "inbox" },
    { type: "inbox", workspace_slug: "  " },
    { type: "chat_done", workspace_slug: "acme" },
    { type: "unknown", workspace_slug: "acme" },
  ])("rejects invalid payload %j", (payload) => {
    expect(parsePushNotificationPayload(payload)).toBeNull();
  });
});

describe("environment and iOS config resolution", () => {
  it("maps Apple aps-environment to backend APNs environments", () => {
    expect(toBackendPushEnvironment("development", "staging")).toBe("sandbox");
    expect(toBackendPushEnvironment("production", "development")).toBe("production");
    expect(toBackendPushEnvironment(undefined, "development")).toBe("sandbox");
    expect(toBackendPushEnvironment(undefined, "staging")).toBe("production");
    expect(toBackendPushEnvironment(undefined, "production")).toBe("production");
  });

  it("resolves bundleIdentifier and environment from Constants.expoConfig", () => {
    expect(resolveIosPushConfig()).toEqual({
      bundleId: "com.xiayue.multica.staging",
      environment: "production",
    });
  });
});

describe("foreground notification display", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    resetPushNotificationsForTest();
  });

  it("suppresses banners only for the item currently open in focus", async () => {
    configureForegroundNotificationHandler();
    expect(state.notificationHandler).not.toBeNull();

    const releaseIssue = registerActiveNotificationTarget({
      type: "issue",
      workspaceSlug: "acme",
      issueId: "issue-1",
    });

    const sameIssue = await state.notificationHandler!({
      request: {
        content: {
          data: {
            type: "inbox",
            workspace_slug: "acme",
            issue_id: "issue-1",
            inbox_item_id: "inbox-1",
          },
        },
      },
    });
    expect(sameIssue).toEqual({
      shouldShowBanner: false,
      shouldShowList: false,
      shouldPlaySound: false,
      shouldSetBadge: false,
    });

    const otherIssue = await state.notificationHandler!({
      request: {
        content: {
          data: {
            type: "inbox",
            workspace_slug: "acme",
            issue_id: "issue-2",
            inbox_item_id: "inbox-2",
          },
        },
      },
    });
    expect(otherIssue).toEqual({
      shouldShowBanner: true,
      shouldShowList: true,
      shouldPlaySound: true,
      shouldSetBadge: false,
    });

    releaseIssue();

    expect(
      shouldSuppressForegroundNotification(
        { type: "chat_done", workspaceSlug: "acme", chatSessionId: "chat-1" },
        { type: "chat", workspaceSlug: "acme", chatSessionId: "chat-1" },
      ),
    ).toBe(true);
    expect(
      shouldSuppressForegroundNotification(
        { type: "chat_done", workspaceSlug: "other", chatSessionId: "chat-1" },
        { type: "chat", workspaceSlug: "acme", chatSessionId: "chat-1" },
      ),
    ).toBe(false);
  });
});

describe("APNs token registration", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    state.platformOS = "ios";
    state.isDevice = true;
    state.stored.clear();
    state.tokenListener = null;
    state.expoConfig = {
      ios: {
        bundleIdentifier: "com.xiayue.multica.staging",
        entitlements: { "aps-environment": "production" },
      },
      extra: { APP_ENV: "staging" },
    };
    apiMock.getToken.mockReturnValue("bearer-token-1");
    resetPushTokenStateForTest();
    resetPushNotificationsForTest();
  });

  it("skips simulators and non-iOS platforms", async () => {
    state.isDevice = false;
    expect(await syncPushNotificationRegistration("user-1")).toBe(false);
    expect(notificationsMock.getPermissionsAsync).not.toHaveBeenCalled();

    state.isDevice = true;
    state.platformOS = "android";
    expect(await syncPushNotificationRegistration("user-1")).toBe(false);
    expect(notificationsMock.getPermissionsAsync).not.toHaveBeenCalled();
  });

  it("requests permissions, fetches native APNs token, and deduplicates uploads", async () => {
    notificationsMock.getPermissionsAsync.mockResolvedValue({
      granted: false,
      canAskAgain: true,
    });
    notificationsMock.requestPermissionsAsync.mockResolvedValue({
      granted: true,
    });
    notificationsMock.getDevicePushTokenAsync.mockResolvedValue({
      type: "ios",
      data: "apns-hex-token-1",
    });

    expect(await syncPushNotificationRegistration("user-1")).toBe(true);
    expect(apiMock.registerPushToken).toHaveBeenCalledExactlyOnceWith({
      platform: "ios",
      token: "apns-hex-token-1",
      bundle_id: "com.xiayue.multica.staging",
      environment: "production",
    });

    // Repeat foreground checks with the same token/user must not re-POST.
    expect(await syncPushNotificationRegistration("user-1")).toBe(false);
    expect(apiMock.registerPushToken).toHaveBeenCalledTimes(1);
  });

  it("does not fetch token when permission is denied", async () => {
    notificationsMock.getPermissionsAsync.mockResolvedValue({
      granted: false,
      canAskAgain: true,
    });
    notificationsMock.requestPermissionsAsync.mockResolvedValue({
      granted: false,
    });

    expect(await syncPushNotificationRegistration("user-1")).toBe(false);
    expect(notificationsMock.getDevicePushTokenAsync).not.toHaveBeenCalled();
    expect(apiMock.registerPushToken).not.toHaveBeenCalled();
  });

  it("uploads rolled APNs tokens received from addPushTokenListener", async () => {
    const unsub = subscribeToPushTokenUpdates("user-1");
    expect(state.tokenListener).not.toBeNull();

    state.tokenListener!({ type: "ios", data: "apns-hex-token-2" });
    await vi.waitFor(() => {
      expect(apiMock.registerPushToken).toHaveBeenCalledWith({
        platform: "ios",
        token: "apns-hex-token-2",
        bundle_id: "com.xiayue.multica.staging",
        environment: "production",
      });
    });

    unsub();
  });
});

describe("notification tap routing and cold/warm start queue", () => {
  beforeEach(() => {
    vi.clearAllMocks();
    state.canDismiss = false;
    resetPushNotificationsForTest();
  });

  it("stages cold-start target before auth finishes and deduplicates identical responses", () => {
    const response = {
      actionIdentifier: notificationsMock.DEFAULT_ACTION_IDENTIFIER,
      notification: {
        date: 1,
        request: {
          identifier: "req-1",
          trigger: { type: "push" as const },
          content: {
            title: "Comment",
            subtitle: null,
            body: "Hello",
            categoryIdentifier: null,
            sound: null,
            data: {
              type: "inbox",
              workspace_slug: "ws-b",
              issue_id: "issue-99",
              inbox_item_id: "inbox-99",
              comment_id: "comment-5",
            },
          },
        },
      },
    };

    const parsed = enqueueNotificationResponse(
      response as unknown as Parameters<typeof enqueueNotificationResponse>[0],
      { currentUserId: null, currentWorkspaceSlug: null },
    );

    expect(parsed).toEqual({
      type: "inbox",
      workspaceSlug: "ws-b",
      issueId: "issue-99",
      inboxItemId: "inbox-99",
      commentId: "comment-5",
    });
    expect(usePushNavigationStore.getState().pendingTarget).toEqual(parsed);
    expect(routerMock.replace).not.toHaveBeenCalled();

    // Duplicate response for the same notification id + action is ignored.
    expect(
      enqueueNotificationResponse(
        response as unknown as Parameters<typeof enqueueNotificationResponse>[0],
        { currentUserId: "user-1", currentWorkspaceSlug: "ws-a" },
      ),
    ).toBeNull();
    expect(routerMock.replace).not.toHaveBeenCalled();
  });

  it("switches workspace first on warm cross-workspace taps", () => {
    state.canDismiss = true;
    const response = {
      actionIdentifier: notificationsMock.DEFAULT_ACTION_IDENTIFIER,
      notification: {
        date: 1,
        request: {
          identifier: "req-2",
          trigger: { type: "push" as const },
          content: {
            title: "Agent",
            subtitle: null,
            body: "Done",
            categoryIdentifier: null,
            sound: null,
            data: {
              type: "chat_done",
              workspace_slug: "ws-b",
              chat_session_id: "session-7",
            },
          },
        },
      },
    };

    enqueueNotificationResponse(
      response as unknown as Parameters<typeof enqueueNotificationResponse>[0],
      { currentUserId: "user-1", currentWorkspaceSlug: "ws-a" },
    );

    expect(routerMock.dismissAll).toHaveBeenCalledOnce();
    expect(routerMock.replace).toHaveBeenCalledWith("/ws-b/inbox");
    expect(usePushNavigationStore.getState().pendingTarget).toEqual({
      type: "chat_done",
      workspaceSlug: "ws-b",
      chatSessionId: "session-7",
    });
  });

  it("builds expo-router actions for inbox (with highlight) and chat_done", () => {
    expect(
      buildNotificationNavigationAction(
        {
          type: "inbox",
          workspaceSlug: "acme",
          issueId: "issue-1",
          inboxItemId: "inbox-1",
          commentId: "comment-3",
        },
        "12345",
      ),
    ).toEqual({
      kind: "issue",
      markInboxItemId: "inbox-1",
      href: {
        pathname: "/[workspace]/issue/[id]",
        params: {
          workspace: "acme",
          id: "issue-1",
          highlight: "comment-3",
          h: "12345",
        },
      },
    });

    expect(
      buildNotificationNavigationAction(
        {
          type: "inbox",
          workspaceSlug: "acme",
          inboxItemId: "inbox-2",
        },
        "12345",
      ),
    ).toEqual({
      kind: "inbox",
      markInboxItemId: "inbox-2",
      href: {
        pathname: "/[workspace]/(tabs)/inbox",
        params: { workspace: "acme" },
      },
    });

    expect(
      buildNotificationNavigationAction(
        {
          type: "chat_done",
          workspaceSlug: "acme",
          chatSessionId: "chat-88",
        },
        "12345",
      ),
    ).toEqual({
      kind: "chat",
      chatSessionId: "chat-88",
      href: {
        pathname: "/[workspace]/(tabs)/chat",
        params: { workspace: "acme" },
      },
    });
  });
});
