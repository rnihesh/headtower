/**
 * Headscale server version probe (server-only).
 *
 * Headscale serves its build info, unauthenticated, at `GET /version`:
 * `{ "version": "0.29.8", "commit": "...", ... }`. Builds from `main` report
 * `"dev"`. Older releases without the endpoint answer 404, which reads as
 * "unknown" rather than an error: the version only refines what the UI says,
 * it never gates the v1 calls Headtower makes.
 */

import { getConfig } from "@/lib/config";

const TIMEOUT_MS = 3_000;

export interface ServerVersion {
  /** The raw version string Headscale reported ("0.29.8", "dev"), or null. */
  raw: string | null;
  /** Parsed major.minor.patch for a release build; null for dev/unknown. */
  semver: { major: number; minor: number; patch: number } | null;
  /** True for a build from main (version "dev"), which runs ahead of releases. */
  dev: boolean;
}

const UNKNOWN: ServerVersion = { raw: null, semver: null, dev: false };

export function parseServerVersion(raw: string | null | undefined): ServerVersion {
  const value = raw?.trim();
  if (!value) return UNKNOWN;
  if (value === "dev" || value.startsWith("dev")) {
    return { raw: value, semver: null, dev: true };
  }
  const m = /^v?(\d+)\.(\d+)\.(\d+)/.exec(value);
  if (!m) return { raw: value, semver: null, dev: false };
  return {
    raw: value,
    semver: { major: Number(m[1]), minor: Number(m[2]), patch: Number(m[3]) },
    dev: false,
  };
}

/**
 * True when the server is 0.30 or newer (or a main build, which already carries
 * the 0.30 changes): `/api/v1` is deprecated there and goes away in 0.33.
 */
export function isV1Deprecated(v: ServerVersion): boolean {
  if (v.dev) return true;
  if (!v.semver) return false;
  return v.semver.major > 0 || v.semver.minor >= 30;
}

/** True for a release older than 0.26, which Headtower does not support. */
export function isTooOld(v: ServerVersion): boolean {
  return !!v.semver && v.semver.major === 0 && v.semver.minor < 26;
}

/** Fetch the control plane's version. Never throws; unknown on any failure. */
export async function getServerVersion(): Promise<ServerVersion> {
  const { headscale } = getConfig();
  if (!headscale) return UNKNOWN;
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), TIMEOUT_MS);
  try {
    const res = await fetch(`${headscale.url}/version`, {
      signal: controller.signal,
      cache: "no-store",
      redirect: "error",
    });
    if (!res.ok) return UNKNOWN;
    const json = (await res.json()) as { version?: unknown };
    return parseServerVersion(typeof json.version === "string" ? json.version : null);
  } catch {
    return UNKNOWN;
  } finally {
    clearTimeout(timer);
  }
}
