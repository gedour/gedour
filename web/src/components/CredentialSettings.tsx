import { Field, inputClass } from "@/components/ui/field";
import { useMe } from "@/hooks/useMe";
import { type CredentialSettings, expiryText, reminderText } from "@/lib/expiry";
import { cn } from "@/lib/utils";
import type { Credential, Me } from "@/types/api";

export function CredentialSettingsFields({
  value,
  onChange,
  errors,
  previousDate,
}: {
  value: CredentialSettings;
  onChange: (v: CredentialSettings) => void;
  errors: Record<string, string>;
  /** The replaced secret's date, which the new one does not take over. */
  previousDate?: string | null;
}) {
  const me = useMe().data as Me;
  const reminder = reminderText(value.expiresOn, Number(value.warnDays), me.reminder);
  return (
    <>
      <Field
        label="Expires on (optional)"
        error={errors.expires_on}
        hint={
          <>
            {previousDate && (
              <span className="block">The old secret&apos;s date: {previousDate}.</span>
            )}
            Some forges, GitLab for one, refuse the token from 00:00 UTC on that date.
            {reminder && <span className="block">{reminder}</span>}
          </>
        }
      >
        {(p) => (
          <input
            {...p}
            type="date"
            value={value.expiresOn}
            onChange={(e) => onChange({ ...value, expiresOn: e.target.value })}
            className={inputClass}
          />
        )}
      </Field>
      {value.expiresOn && (
        <Field label="Warn me, days before" error={errors.expiry_warn_days}>
          {(p) => (
            <input
              {...p}
              type="number"
              min={1}
              max={365}
              value={value.warnDays}
              onChange={(e) => onChange({ ...value, warnDays: e.target.value })}
              className={cn(inputClass, "w-28")}
            />
          )}
        </Field>
      )}
      <Field
        label="Note (optional)"
        error={errors.note}
        hint="Where the token comes from, the permissions it needs. Not encrypted: put no secret here."
      >
        {(p) => (
          <textarea
            {...p}
            rows={3}
            maxLength={1000}
            value={value.note}
            onChange={(e) => onChange({ ...value, note: e.target.value })}
            className={cn(inputClass, "h-auto py-2")}
          />
        )}
      </Field>
    </>
  );
}

/** Shown in the warning period and after the date; nothing otherwise. */
export function ExpiryBadge({ credential }: { credential: Credential }) {
  const text = expiryText(credential);
  if (!text) return null;
  const days = credential.expires_in_days ?? 0;
  return (
    <span
      className={cn(
        "inline-flex w-fit items-center rounded-md px-2 py-0.5 text-xs font-medium whitespace-nowrap ring-1 ring-inset",
        days > 0
          ? "bg-amber-500/12 text-amber-800 ring-amber-600/25 dark:text-amber-300"
          : "bg-rose-500/12 text-rose-800 ring-rose-600/25 dark:text-rose-300",
      )}
    >
      {text}
    </span>
  );
}
