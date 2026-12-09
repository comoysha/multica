import { Platform } from "react-native";
import Constants from "expo-constants";
import * as Device from "expo-device";
import * as Notifications from "expo-notifications";
import { router } from "expo-router";
import { create } from "zustand";
import type { PushEnvironment } from "@/data/api";
import { registerDevicePushToken } from "@/data/mutations/push-tokens";

export type InboxPushTarget = {
  type: "inbox";
  workspaceSlug: string;
  issueId?: string;
  inboxItemId?: string;
  commentId?: string;
};

export type ChatDonePushTarget = {
  type: "chat_done";
  workspaceSlug: string;
  chatSessionId: string;
  taskId?: string;
};

export type PushNotificationTarget = InboxPushTarget | ChatDonePushTarget;

export type ActiveNotificationTarget =
  | { type: "issue"; workspaceSlug: string; issueId: string }
  | { type: "chat"; workspaceSlug: string; chatSessionId: string };

export type NotificationNavigationAction =
  | {
      kind: "issue";
      markInboxItemId?: string;
      href: {
        pathname: "/[workspace]/issue/[id]";
        params: {
          workspace: string;
          id: string;
          highlight?: string;
          h?: string;
        };
      };
    }
  | {
      kind: "inbox";
      markInboxItemId?: string;
      href: {
        pathname: "/[workspace]/(tabs)/inbox";
        params: { workspace: string };
      };
    }
  | {
      kind: "chat";
      chatSessionId: string;
      href: {
        pathname: "/[workspace]/(tabs)/chat";
        params: { workspace: string };
      };
    };

interface PushNavigationState {
  pendingTarget: PushNotificationTarget | null;
  setPendingTarget: (target: PushNotificationTarget | null) => void;
  consumePendingTarget: (
    expectedWorkspaceSlug?: string,
  ) => PushNotificationTarget | null;
  clearPendingTarget: () => void;
}

export const usePushNavigationStore = create<PushNavigationState>((set, get) => ({
  pendingTarget: null,
  setPendingTarget: (target) => set({ pendingTarget: target }),
  consumePendingTarget: (expectedWorkspaceSlug) => {
    const current = get().pendingTarget;
    if (!current) return null;
    if (
      expectedWorkspaceSlug !== undefined &&
      current.workspaceSlug !== expectedWorkspaceSlug
    ) {
      return null;
    }
    set({ pendingTarget: null });
    return current;
  },
  clearPendingTarget: () => set({ pendingTarget: null }),
}));

let activeReadingTarget: ActiveNotificationTarget | null = null;
const handledResponseKeys = new Set<string>();
const MAX_HANDLED_RESPONSE_KEYS = 50;

function readNonEmptyString(
  record: Record<string, unknown>,
  key: string,
): string | undefined {
  const value = record[key];
  if (typeof value !== "string") return undefined;
  const trimmed = value.trim();
  return trimmed.length > 0 ? trimmed : undefined;
}

/**
 * Parse and validate APNs notification `content.data` emitted by the server
 * dispatcher (`inbox:new` -> `type: "inbox"`, `chat:done` -> `type: "chat_done"`).
 */
export function parsePushNotificationPayload(
  data: unknown,
): PushNotificationTarget | null {
  if (!data || typeof data !== "object" || Array.isArray(data)) {
    return null;
  }
  const record = data as Record<string, unknown>;
  const type = readNonEmptyString(record, "type");
  const workspaceSlug = readNonEmptyString(record, "workspace_slug");
  if (!type || !workspaceSlug) return null;

  if (type === "inbox") {
    const issueId = readNonEmptyString(record, "issue_id");
    const inboxItemId = readNonEmptyString(record, "inbox_item_id");
    const commentId =
      readNonEmptyString(record, "comment_id") ??
      readNonEmptyString(record, "highlight");
    return {
      type: "inbox",
      workspaceSlug,
      ...(issueId ? { issueId } : {}),
      ...(inboxItemId ? { inboxItemId } : {}),
      ...(commentId ? { commentId } : {}),
    };
  }

  if (type === "chat_done") {
    const chatSessionId = readNonEmptyString(record, "chat_session_id");
    if (!chatSessionId) return null;
    const taskId = readNonEmptyString(record, "task_id");
    return {
      type: "chat_done",
      workspaceSlug,
      chatSessionId,
      ...(taskId ? { taskId } : {}),
    };
  }

  return null;
}

/**
 * Map Apple's `aps-environment` entitlement ("development" | "production") to
 * the backend push registration `environment` ("sandbox" | "production").
 */
export function toBackendPushEnvironment(
  apsEnvironment?: string | null,
  appEnv?: string | null,
): PushEnvironment {
  const normalizedAps = apsEnvironment?.trim().toLowerCase();
  if (normalizedAps === "production") return "production";
  if (normalizedAps === "development" || normalizedAps === "sandbox") {
    return "sandbox";
  }
  const normalizedAppEnv = appEnv?.trim().toLowerCase();
  if (normalizedAppEnv === "development") return "sandbox";
  if (normalizedAppEnv === "staging" || normalizedAppEnv === "production") {
    return "production";
  }
  return typeof __DEV__ !== "undefined" && __DEV__ ? "sandbox" : "production";
}

export function resolveIosPushConfig(): {
  bundleId: string;
  environment: PushEnvironment;
} | null {
  const iosConfig = Constants.expoConfig?.ios as
    | {
        bundleIdentifier?: string;
        entitlements?: Record<string, unknown>;
      }
    | undefined;
  const bundleId = iosConfig?.bundleIdentifier?.trim();
  if (!bundleId) return null;

  const rawApsEnv = iosConfig?.entitlements?.["aps-environment"];
  const apsEnv = typeof rawApsEnv === "string" ? rawApsEnv : undefined;
  const rawAppEnv = Constants.expoConfig?.extra?.APP_ENV;
  const appEnv = typeof rawAppEnv === "string" ? rawAppEnv : undefined;

  return {
    bundleId,
    environment: toBackendPushEnvironment(apsEnv, appEnv),
  };
}

export function registerActiveNotificationTarget(
  target: ActiveNotificationTarget,
): () => void {
  activeReadingTarget = target;
  return () => {
    if (activeReadingTarget === target) {
      activeReadingTarget = null;
    }
  };
}

export function getActiveNotificationTarget(): ActiveNotificationTarget | null {
  return activeReadingTarget;
}

export function shouldSuppressForegroundNotification(
  target: PushNotificationTarget | null,
  active: ActiveNotificationTarget | null,
): boolean {
  if (!target || !active) return false;
  if (target.workspaceSlug !== active.workspaceSlug) return false;
  if (target.type === "inbox" && active.type === "issue") {
    return target.issueId !== undefined && target.issueId === active.issueId;
  }
  if (target.type === "chat_done" && active.type === "chat") {
    return target.chatSessionId === active.chatSessionId;
  }
  return false;
}

export function configureForegroundNotificationHandler(): void {
  Notifications.setNotificationHandler({
    handleNotification: async (notification) => {
      const target = parsePushNotificationPayload(
        notification.request.content.data,
      );
      if (shouldSuppressForegroundNotification(target, activeReadingTarget)) {
        return {
          shouldShowBanner: false,
          shouldShowList: false,
          shouldPlaySound: false,
          shouldSetBadge: false,
        };
      }
      return {
        shouldShowBanner: true,
        shouldShowList: true,
        shouldPlaySound: true,
        shouldSetBadge: false,
      };
    },
  });
}

function isPushPermissionGranted(
  status: Notifications.NotificationPermissionsStatus,
): boolean {
  if (status.granted) return true;
  const iosStatus = status.ios?.status;
  return (
    iosStatus === Notifications.IosAuthorizationStatus.AUTHORIZED ||
    iosStatus === Notifications.IosAuthorizationStatus.PROVISIONAL ||
    iosStatus === Notifications.IosAuthorizationStatus.EPHEMERAL
  );
}

/**
 * Request notification permission on physical iOS devices, retrieve the native
 * APNs device push token (`getDevicePushTokenAsync`), and upload it when the
 * registration fingerprint changed.
 */
export async function syncPushNotificationRegistration(
  userId: string,
): Promise<boolean> {
  if (Platform.OS !== "ios" || !Device.isDevice || !userId) {
    return false;
  }
  const config = resolveIosPushConfig();
  if (!config) {
    console.warn("[push] missing ios.bundleIdentifier; skipping APNs registration");
    return false;
  }

  try {
    let permissions = await Notifications.getPermissionsAsync();
    if (!isPushPermissionGranted(permissions) && permissions.canAskAgain !== false) {
      permissions = await Notifications.requestPermissionsAsync({
        ios: {
          allowAlert: true,
          allowBadge: true,
          allowSound: true,
        },
      });
    }
    if (!isPushPermissionGranted(permissions)) {
      return false;
    }

    const deviceToken = await Notifications.getDevicePushTokenAsync();
    if (deviceToken.type !== "ios" || typeof deviceToken.data !== "string") {
      return false;
    }
    const token = deviceToken.data.trim();
    if (!token) return false;

    return await registerDevicePushToken({
      userId,
      token,
      bundleId: config.bundleId,
      environment: config.environment,
    });
  } catch (err) {
    console.warn("[push] APNs registration flow failed", err);
    return false;
  }
}

export function subscribeToPushTokenUpdates(userId: string): () => void {
  if (Platform.OS !== "ios" || !Device.isDevice || !userId) {
    return () => {};
  }
  const subscription = Notifications.addPushTokenListener((deviceToken) => {
    if (deviceToken.type !== "ios" || typeof deviceToken.data !== "string") {
      return;
    }
    const token = deviceToken.data.trim();
    const config = resolveIosPushConfig();
    if (!token || !config) return;
    void registerDevicePushToken({
      userId,
      token,
      bundleId: config.bundleId,
      environment: config.environment,
    });
  });
  return () => subscription.remove();
}

function recordHandledResponse(
  response: Notifications.NotificationResponse,
): boolean {
  const key = `${response.notification.request.identifier}:${response.actionIdentifier}`;
  if (handledResponseKeys.has(key)) return false;
  if (handledResponseKeys.size >= MAX_HANDLED_RESPONSE_KEYS) {
    const oldest = handledResponseKeys.values().next().value;
    if (oldest !== undefined) handledResponseKeys.delete(oldest);
  }
  handledResponseKeys.add(key);
  return true;
}

/**
 * Consume a notification tap response into `usePushNavigationStore` and, when
 * the user is signed into a different workspace (or workspace-less route),
 * trigger switching to the target workspace layout so it can finish routing
 * after workspace membership + Zustand state hydrate.
 */
export function enqueueNotificationResponse(
  response: Notifications.NotificationResponse | null | undefined,
  opts?: {
    currentUserId?: string | null;
    currentWorkspaceSlug?: string | null;
  },
): PushNotificationTarget | null {
  if (!response) return null;
  if (
    response.actionIdentifier &&
    response.actionIdentifier !== Notifications.DEFAULT_ACTION_IDENTIFIER
  ) {
    return null;
  }
  const target = parsePushNotificationPayload(
    response.notification.request.content.data,
  );
  if (!target) return null;
  if (!recordHandledResponse(response)) return null;

  usePushNavigationStore.getState().setPendingTarget(target);

  if (
    opts?.currentUserId &&
    opts.currentWorkspaceSlug !== target.workspaceSlug
  ) {
    if (router.canDismiss()) {
      router.dismissAll();
    }
    router.replace(`/${target.workspaceSlug}/inbox`);
  }

  return target;
}

export function buildNotificationNavigationAction(
  target: PushNotificationTarget,
  historyToken: string,
): NotificationNavigationAction {
  if (target.type === "chat_done") {
    return {
      kind: "chat",
      chatSessionId: target.chatSessionId,
      href: {
        pathname: "/[workspace]/(tabs)/chat",
        params: { workspace: target.workspaceSlug },
      },
    };
  }

  if (target.issueId) {
    return {
      kind: "issue",
      markInboxItemId: target.inboxItemId,
      href: {
        pathname: "/[workspace]/issue/[id]",
        params: {
          workspace: target.workspaceSlug,
          id: target.issueId,
          ...(target.commentId
            ? { highlight: target.commentId, h: historyToken }
            : {}),
        },
      },
    };
  }

  return {
    kind: "inbox",
    markInboxItemId: target.inboxItemId,
    href: {
      pathname: "/[workspace]/(tabs)/inbox",
      params: { workspace: target.workspaceSlug },
    },
  };
}

export function resetPushNotificationsForTest(): void {
  activeReadingTarget = null;
  handledResponseKeys.clear();
  usePushNavigationStore.getState().clearPendingTarget();
}
