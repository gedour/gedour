import type { Credential, Me } from "@/types/api";

const DEFAULT_WARN_DAYS = 14;

/** The optional settings of a credential, as typed. */
export interface CredentialSettings {
  expiresOn: string;
  warnDays: string;
  note: string;
}

export const NO_SETTINGS: CredentialSettings = {
  expiresOn: "",
  warnDays: String(DEFAULT_WARN_DAYS),
  note: "",
};

export const settingsOf = (c: Credential): CredentialSettings => ({
  expiresOn: c.expires_on ?? "",
  warnDays: String(c.expiry_warn_days),
  note: c.note,
});

/** The days as the API takes them: only next to a date, and an emptied field is refused by the server, not defaulted. */
export const warnDaysOf = (s: CredentialSettings) => (s.expiresOn ? Number(s.warnDays) : undefined);

/** Names of the fields shown, for unplaced(). */
export const settingsFields = (s: CredentialSettings) => [
  "expires_on",
  "note",
  ...(s.expiresOn ? ["expiry_warn_days"] : []),
];

/** What to warn of, from the server's count of UTC days; null outside the warning period (023-AC35). */
export function expiryText(c: Pick<Credential, "expires_in_days" | "expiry_warn_days">) {
  const days = c.expires_in_days;
  if (days === null || days > c.expiry_warn_days) return null;
  if (days < 0) return "Expired";
  if (days === 0) return "Expires today";
  return days === 1 ? "Expires in 1 day" : `Expires in ${days} days`;
}

/** now's wall clock in tz as "yyyy-mm-dd hh:mm", which sorts as time does. */
const wall = (at: Date, tz: string) =>
  new Intl.DateTimeFormat("sv-SE", { timeZone: tz, dateStyle: "short", timeStyle: "short" }).format(
    at,
  );

/**
 * When the reminder for a date (yyyy-mm-dd) goes out, as pkg/route remindAt has it: at the user's time on the day half
 * the days are left, by the start of the date in UTC at the latest, at once when that has passed. Null without a valid
 * date and days, or once the date is over.
 */
export function reminderText(
  date: string,
  warnDays: number,
  reminder: Me["reminder"],
  now: Date = new Date(),
) {
  const start = new Date(`${date}T00:00:00Z`);
  if (Number.isNaN(start.getTime()) || !(warnDays >= 1 && warnDays <= 365)) return null;
  if (now.getTime() >= start.getTime() + 86_400_000) return null;
  const day = new Date(start);
  day.setUTCDate(day.getUTCDate() - Math.ceil(warnDays / 2));
  const tz = reminder.tz ?? "UTC";
  let at = `${day.toISOString().slice(0, 10)} ${reminder.time}`;
  try {
    const latest = wall(start, tz);
    if (at > latest) at = latest;
    if (wall(now, tz) >= at)
      return "Unless a message already warned you of this date, a reminder goes out at once.";
  } catch {
    return null; // a zone the server knows and this browser does not
  }
  return `Unless a message already warned you of this date, a reminder goes out on ${at.replace(" ", " at ")} (${tz}).`;
}

/** The fields the user changed since the form opened: an untouched one must not undo an edit made elsewhere. */
export function changedSettings(from: CredentialSettings, to: CredentialSettings) {
  return {
    expires_on: to.expiresOn === from.expiresOn ? undefined : to.expiresOn,
    expiry_warn_days: to.warnDays === from.warnDays ? undefined : warnDaysOf(to),
    note: to.note === from.note ? undefined : to.note,
  };
}

/** The error of a form whose date is half typed: its value reads as empty, which would clear the stored one. */
export function dateError(form: HTMLFormElement): Record<string, string> | null {
  const input = form.querySelector<HTMLInputElement>("input[type=date]");
  return input?.validity.badInput ? { expires_on: "complete the date, or clear it" } : null;
}
