import * as SecureStore from "expo-secure-store";
import { api, ApiError, type PushEnvironment } from "@/data/api";
import { sessionEpochChanged, currentSessionEpoch } from "@/data/session-epoch";

const PUSH_REGISTRATION_KEY = "multica_push_registration";

export interface StoredPushRegistration {
  userId: string;
  token: string;
  bundleId: string;
  environment: PushEnvironment;
}

let cachedRegistration: StoredPushRegistration | null | undefined;
let inFlightRegistration: Promise<boolean> | null = null;
let inFlightFingerprint: string | null = null;

export function buildPushRegistrationFingerprint(
  registration: StoredPushRegistration,
): string {
  return JSON.stringify([
    registration.userId,
    registration.bundleId,
    registration.environment,
    registration.token,
  ]);
}

function parseStoredRegistration(
  raw: string | null,
): StoredPushRegistration | null {
  if (!raw) return null;
  try {
    const parsed = JSON.parse(raw) as Partial<StoredPushRegistration>;
    if (
      typeof parsed.userId === "string" &&
      parsed.userId.length > 0 &&
      typeof parsed.token === "string" &&
      parsed.token.length > 0 &&
      typeof parsed.bundleId === "string" &&
      parsed.bundleId.length > 0 &&
      (parsed.environment === "production" || parsed.environment === "sandbox")
    ) {
      return {
        userId: parsed.userId,
        token: parsed.token,
        bundleId: parsed.bundleId,
        environment: parsed.environment,
      };
    }
  } catch {
    // Ignore corrupted storage entries and re-register on the next pass.
  }
  return null;
}

export async function readStoredPushRegistration(): Promise<StoredPushRegistration | null> {
  if (cachedRegistration !== undefined) {
    return cachedRegistration;
  }
  try {
    const raw = await SecureStore.getItemAsync(PUSH_REGISTRATION_KEY);
    cachedRegistration = parseStoredRegistration(raw);
  } catch {
    cachedRegistration = null;
  }
  return cachedRegistration;
}

async function writeStoredPushRegistration(
  registration: StoredPushRegistration,
): Promise<void> {
  cachedRegistration = registration;
  try {
    await SecureStore.setItemAsync(
      PUSH_REGISTRATION_KEY,
      JSON.stringify(registration),
    );
  } catch (err) {
    console.warn("[push] failed to persist registration fingerprint", err);
  }
}

export async function clearStoredPushRegistration(): Promise<void> {
  cachedRegistration = null;
  try {
    await SecureStore.deleteItemAsync(PUSH_REGISTRATION_KEY);
  } catch (err) {
    console.warn("[push] failed to clear registration fingerprint", err);
  }
}

/**
 * Register the current iOS APNs device token if it differs from the last
 * successfully uploaded fingerprint for this user/bundle/environment.
 * Returns true when a server registration request succeeded, false when
 * skipped (unchanged fingerprint / signed out) or failed.
 */
export async function registerDevicePushToken(
  registration: StoredPushRegistration,
): Promise<boolean> {
  const fingerprint = buildPushRegistrationFingerprint(registration);
  const existing = await readStoredPushRegistration();
  if (existing && buildPushRegistrationFingerprint(existing) === fingerprint) {
    return false;
  }

  if (inFlightRegistration && inFlightFingerprint === fingerprint) {
    return inFlightRegistration;
  }

  const epochAtStart = currentSessionEpoch();
  const promise = (async () => {
    try {
      await api.registerPushToken({
        platform: "ios",
        token: registration.token,
        bundle_id: registration.bundleId,
        environment: registration.environment,
      });
      if (sessionEpochChanged(epochAtStart) || !api.getToken()) {
        return false;
      }
      await writeStoredPushRegistration(registration);
      return true;
    } catch (err) {
      if (!(err instanceof ApiError) || err.status !== 401) {
        console.warn("[push] failed to register APNs token", err);
      }
      return false;
    } finally {
      if (inFlightFingerprint === fingerprint) {
        inFlightRegistration = null;
        inFlightFingerprint = null;
      }
    }
  })();

  inFlightRegistration = promise;
  inFlightFingerprint = fingerprint;
  return promise;
}

/**
 * Best-effort server cleanup of the last registered APNs token on manual
 * sign-out or 401 session teardown. Clears the local fingerprint immediately
 * so a subsequent login always re-registers the device token.
 */
export async function unregisterStoredPushToken(opts?: {
  authToken?: string | null;
}): Promise<void> {
  const stored =
    cachedRegistration !== undefined
      ? cachedRegistration
      : await readStoredPushRegistration();
  // Clear in-memory state synchronously so a fast re-sign-in never skips
  // re-registration while SecureStore deletion is still in flight.
  cachedRegistration = null;
  const clearPromise = clearStoredPushRegistration();
  const token = opts?.authToken ?? api.getToken();
  if (!stored || !token) {
    await clearPromise;
    return;
  }

  try {
    await Promise.all([
      clearPromise,
      api.deletePushToken(
        {
          token: stored.token,
          bundle_id: stored.bundleId,
        },
        {
          authToken: token,
          skipUnauthorizedHandler: true,
        },
      ),
    ]);
  } catch (err) {
    if (!(err instanceof ApiError) || err.status !== 401) {
      console.warn("[push] failed to unregister APNs token", err);
    }
  }
}

export function resetPushTokenStateForTest(): void {
  cachedRegistration = undefined;
  inFlightRegistration = null;
  inFlightFingerprint = null;
}
