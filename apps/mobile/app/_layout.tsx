import "../global.css";

import { useEffect, useRef } from "react";
import { AppState, type AppStateStatus } from "react-native";
import * as Notifications from "expo-notifications";
import { Stack, ThemeProvider, router } from "expo-router";
import { StatusBar } from "expo-status-bar";
import { GestureHandlerRootView } from "react-native-gesture-handler";
import { SafeAreaProvider } from "react-native-safe-area-context";
import { KeyboardProvider } from "react-native-keyboard-controller";
import { QueryClientProvider, useQueryClient } from "@tanstack/react-query";
import { PortalHost } from "@rn-primitives/portal";
import { api } from "@/data/api";
import { maybeRenewSession } from "@/data/session-renewal";
import { queryClient } from "@/data/query-client";
import { setBeforeLogoutHandler, useAuthStore } from "@/data/auth-store";
import { localAuthToken } from "@/data/local-auth";
import { unregisterStoredPushToken } from "@/data/mutations/push-tokens";
import { useWorkspaceStore } from "@/data/workspace-store";
import { SessionActivityBoundary } from "@/components/auth/session-activity-boundary";
import { LightboxProvider, prewarmHighlighter } from "@/lib/markdown";
import {
  configureForegroundNotificationHandler,
  enqueueNotificationResponse,
  subscribeToPushTokenUpdates,
  syncPushNotificationRegistration,
  usePushNavigationStore,
} from "@/lib/push-notifications";
import { NAV_THEME } from "@/lib/theme";
import { useColorScheme } from "@/lib/use-color-scheme";
import { MobileI18nProvider } from "@/lib/i18n";

// Expo Router shows this instead of the app when any screen throws while
// rendering, so one broken screen no longer closes the app.
export { RootErrorBoundary as ErrorBoundary } from "@/components/root-error-boundary";

// Kick off Shiki highlighter init at module load — fires once per process,
// finishes before the user navigates to any screen with a code block. If
// init fails (engine unavailable) the highlighter falls back to plain
// text; nothing here is allowed to throw.
prewarmHighlighter();
configureForegroundNotificationHandler();

function PushNotificationsInitializer() {
  const userId = useAuthStore((s) => s.user?.id ?? null);

  useEffect(() => {
    setBeforeLogoutHandler((authToken) => {
      usePushNavigationStore.getState().clearPendingTarget();
      return unregisterStoredPushToken({ authToken });
    });

    void Notifications.getLastNotificationResponseAsync()
      .then((response) => {
        if (!response) return;
        enqueueNotificationResponse(response, {
          currentUserId: useAuthStore.getState().user?.id ?? null,
          currentWorkspaceSlug:
            useWorkspaceStore.getState().currentWorkspaceSlug,
        });
        return Notifications.clearLastNotificationResponseAsync().catch(
          () => undefined,
        );
      })
      .catch(() => undefined);

    const responseSub = Notifications.addNotificationResponseReceivedListener(
      (response) => {
        enqueueNotificationResponse(response, {
          currentUserId: useAuthStore.getState().user?.id ?? null,
          currentWorkspaceSlug:
            useWorkspaceStore.getState().currentWorkspaceSlug,
        });
      },
    );

    return () => {
      setBeforeLogoutHandler(null);
      responseSub.remove();
    };
  }, []);

  useEffect(() => {
    if (!userId) return;
    void syncPushNotificationRegistration(userId);
    const unsubToken = subscribeToPushTokenUpdates(userId);
    const appStateSub = AppState.addEventListener(
      "change",
      (status: AppStateStatus) => {
        if (status === "active") {
          void syncPushNotificationRegistration(userId);
        }
      },
    );
    return () => {
      unsubToken();
      appStateSub.remove();
    };
  }, [userId]);

  return null;
}

function AuthInitializer({ children }: { children: React.ReactNode }) {
  const initialize = useAuthStore((s) => s.initialize);
  const qc = useQueryClient();
  // Idempotent guard: 401 on multiple in-flight requests would otherwise
  // logout/navigate repeatedly during the same session-expire moment.
  const signingOutRef = useRef(false);

  useEffect(() => {
    // Wire 401 handling onto the shared ApiClient singleton. Must be set
    // before any request fires — initialize() below kicks off the first
    // getMe() call, so do this synchronously first.
    api.setOptions({
      onUnauthorized: () => {
        if (signingOutRef.current) return;
        signingOutRef.current = true;
        void (async () => {
          await useAuthStore.getState().logout();
          await useWorkspaceStore.getState().clear();
          qc.clear();
          if (localAuthToken) {
            router.replace("/");
          } else {
            router.replace("/login");
          }
          // Reset on next tick so a fresh session can hit 401 again later
          // without being silently swallowed.
          setTimeout(() => {
            signingOutRef.current = false;
          }, 0);
        })();
      },
    });
    // Launch check for the sliding session (MUL-7436). Runs after the token
    // is restored and the identity probe has settled, so it never races the
    // first getMe(); a no-op when there is no session to extend.
    void initialize().then(() => maybeRenewSession());
  }, [initialize, qc]);

  // Foreground transitions are one of the two "someone is using this" signals;
  // SessionActivityBoundary below supplies the other, so an app that stays
  // foregrounded for longer than the check interval still renews. Deliberately
  // not a timer: a backgrounded or untouched app must not keep the session of
  // someone who stopped using it alive.
  useEffect(() => {
    const sub = AppState.addEventListener("change", (status: AppStateStatus) => {
      if (status === "active") maybeRenewSession();
    });
    return () => sub.remove();
  }, []);

  return <>{children}</>;
}

export default function RootLayout() {
  const { colorScheme, isDarkColorScheme } = useColorScheme();
  return (
    <GestureHandlerRootView style={{ flex: 1 }}>
      <MobileI18nProvider>
        <SafeAreaProvider>
          <KeyboardProvider>
            <QueryClientProvider client={queryClient}>
              <ThemeProvider value={NAV_THEME[colorScheme]}>
                <AuthInitializer>
                  <PushNotificationsInitializer />
                  <SessionActivityBoundary>
                    <LightboxProvider>
                      <StatusBar style={isDarkColorScheme ? "light" : "dark"} />
                      <Stack screenOptions={{ headerShown: false }}>
                        <Stack.Screen name="index" />
                        <Stack.Screen name="(auth)" />
                        <Stack.Screen name="(app)" />
                      </Stack>
                      <PortalHost />
                    </LightboxProvider>
                  </SessionActivityBoundary>
                </AuthInitializer>
              </ThemeProvider>
            </QueryClientProvider>
          </KeyboardProvider>
        </SafeAreaProvider>
      </MobileI18nProvider>
    </GestureHandlerRootView>
  );
}
