import { useMutation, useQueryClient } from "@tanstack/react-query";
import { ChevronRight, KeyRound } from "lucide-react";
import { useId, useState } from "react";
import { Link } from "react-router";

import { updateMe } from "@/api/client";
import { Button } from "@/components/ui/button";
import { Field, inputClass } from "@/components/ui/field";
import { useToast } from "@/hooks/toast";
import { useMe } from "@/hooks/useMe";
import { browserTimeZone, timeZones } from "@/lib/channels";
import { fieldErrors, unplaced } from "@/lib/problems";
import { cn } from "@/lib/utils";

import type { NavItem } from "@/nav";
import type { Me } from "@/types/api";

export function SettingsPage({ item }: { item: NavItem }) {
  const { reminder } = useMe().data as Me;
  return (
    <div className="mx-auto flex w-full max-w-5xl flex-col gap-8 px-5 py-8 md:px-10 md:py-12">
      <title>{`${item.label} – gedour`}</title>
      <h1 className="font-display text-3xl font-semibold tracking-tight">{item.label}</h1>
      <ul className="grid gap-3 sm:grid-cols-2">
        <li>
          <Link
            to="/settings/credentials"
            className="flex items-center gap-4 rounded-xl border border-line bg-surface px-5 py-4 transition-colors hover:border-beacon/50 hover:bg-beacon-soft/30"
          >
            <KeyRound aria-hidden className="size-5 text-muted" />
            <span className="flex flex-1 flex-col">
              <span className="font-medium">Credentials</span>
              <span className="text-sm text-muted">
                Tokens and registry logins for your watches
              </span>
            </span>
            <ChevronRight aria-hidden className="size-4 text-muted" />
          </Link>
        </li>
      </ul>
      {/* Remounted when the stored value changes elsewhere: old values would read as saved, and Save would restore them. */}
      <ReminderForm key={`${reminder.time} ${reminder.tz ?? ""}`} reminder={reminder} />
    </div>
  );
}

function ReminderForm({ reminder }: Pick<Me, "reminder">) {
  const [time, setTime] = useState(reminder.time);
  const [tz, setTz] = useState(reminder.tz ?? browserTimeZone);
  const [zones] = useState(timeZones);
  const [errors, setErrors] = useState<Record<string, string>>({});
  const zoneList = useId();
  const titleId = useId();
  const client = useQueryClient();
  const toast = useToast();
  const save = useMutation({
    mutationFn: () => updateMe({ reminder: { time, tz } }),
    onSuccess: (r) => {
      client.setQueryData<Me>(["me"], (me) => me && { ...me, reminder: r.reminder });
      toast("Saved the reminder time");
    },
    onError: (err) => setErrors(fieldErrors(err)),
  });
  return (
    <form
      noValidate
      aria-labelledby={titleId}
      className="flex flex-col gap-4 rounded-xl border border-line bg-surface p-5 sm:p-6"
      onSubmit={(e) => {
        e.preventDefault();
        setErrors({});
        save.mutate();
      }}
    >
      <div className="flex flex-col gap-1">
        <h2 id={titleId} className="font-display text-lg font-semibold">
          Expiry reminders
        </h2>
        <p className="max-w-prose text-sm text-muted">
          When a credential is about to expire and no digest warned you of it, gedour sends one
          message at this time, halfway through its warning period.
        </p>
      </div>
      {unplaced(errors, ["reminder.time", "reminder.tz"]).map((m) => (
        <p key={m} role="alert" className="text-sm text-rose-700 dark:text-rose-300">
          {m}
        </p>
      ))}
      <div className="flex flex-wrap items-start gap-4">
        <Field label="Time" error={errors["reminder.time"]}>
          {(p) => (
            <input
              {...p}
              type="time"
              value={time}
              onChange={(e) => setTime(e.target.value)}
              className={cn(inputClass, "w-32")}
            />
          )}
        </Field>
        <Field
          label="Time zone"
          error={errors["reminder.tz"]}
          hint={
            reminder.tz === null
              ? "Suggested from this browser. Until you save, reminders use UTC."
              : "The time is local to this zone."
          }
          className="w-72 max-w-full"
        >
          {(p) => (
            <>
              <input
                {...p}
                list={zoneList}
                value={tz}
                spellCheck={false}
                autoComplete="off"
                placeholder="UTC"
                onChange={(e) => setTz(e.target.value)}
                className={cn(inputClass, "font-mono")}
              />
              <datalist id={zoneList}>
                {zones.map((z) => (
                  <option key={z} value={z} />
                ))}
              </datalist>
            </>
          )}
        </Field>
      </div>
      <Button type="submit" variant="primary" className="w-fit" disabled={save.isPending}>
        {save.isPending ? "Saving…" : "Save"}
      </Button>
    </form>
  );
}
