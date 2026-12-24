import { describe, expect, it } from "vitest";

import { expiryText, reminderText } from "@/lib/expiry";

// 023-AC26, 023-AC35: the wording follows the server's day count alone.
describe("expiryText", () => {
  it.each([
    [null, 14, null],
    [15, 14, null],
    [14, 14, "Expires in 14 days"],
    [3, 2, null],
    [1, 14, "Expires in 1 day"],
    [0, 14, "Expires today"],
    [-1, 14, "Expired"],
  ])("%s days left, warned %s before: %s", (days, warn, want) => {
    expect(expiryText({ expires_in_days: days, expiry_warn_days: warn })).toBe(want);
  });
});

// 023-AC47: the day pkg/route TestRemindAt expects for the same dates, with the user's time and zone.
describe("reminderText", () => {
  const paris = { time: "08:00", tz: "Europe/Paris" };
  const now = new Date("2027-01-07T23:59:00Z");
  it.each([
    ["2027-01-15", 14, "2027-01-08"],
    ["2027-01-15", 1, "2027-01-14"],
    ["2027-01-16", 15, "2027-01-08"],
    ["2027-03-01", 14, "2027-02-22"],
  ])("%s, %s days: %s", (date, warn, day) => {
    expect(reminderText(date, warn, paris, now)).toBe(
      `Unless a message already warned you of this date, a reminder goes out on ${day} at 08:00 (Europe/Paris).`,
    );
  });
  // The cap, a time already past, and a zone whose day is not UTC's.
  it.each([
    [
      "2027-01-15",
      1,
      "23:00",
      "America/Los_Angeles",
      "2027-01-08T00:00:00Z",
      "on 2027-01-14 at 16:00 (America/Los_Angeles)",
    ],
    ["2027-01-15", 14, "14:30", null, "2027-01-08T14:29:00Z", "on 2027-01-08 at 14:30 (UTC)"],
    ["2027-01-15", 14, "14:30", null, "2027-01-08T14:30:00Z", "at once"],
    ["2027-01-15", 14, "14:30", null, "2027-01-12T00:00:00Z", "at once"],
    ["2027-01-15", 14, "14:30", null, "2027-01-15T23:59:00Z", "at once"],
    [
      "2027-01-15",
      14,
      "20:00",
      "America/Los_Angeles",
      "2027-01-09T02:00:00Z",
      "on 2027-01-08 at 20:00 (America/Los_Angeles)",
    ],
    ["2027-01-15", 14, "08:00", "Pacific/Auckland", "2027-01-07T19:00:00Z", "at once"],
  ])("%s, %s days, %s %s, now %s: %s", (date, warn, time, tz, at, want) => {
    expect(reminderText(date, warn, { time, tz }, new Date(at))).toBe(
      `Unless a message already warned you of this date, a reminder goes out ${want}.`,
    );
  });
  it("says nothing without a date, a valid number of days, or once the date is over", () => {
    expect(reminderText("", 14, paris, now)).toBeNull();
    expect(reminderText("2027-01-15", 0, paris, now)).toBeNull();
    expect(reminderText("2027-01-15", 366, paris, now)).toBeNull();
    expect(reminderText("2027-01-06", 14, paris, now)).toBeNull();
    expect(reminderText("2027-01-15", 14, { time: "08:00", tz: "Gone/Nowhere" }, now)).toBeNull();
  });
  it("reads an unsaved zone as UTC", () => {
    expect(reminderText("2027-01-15", 14, { time: "14:30", tz: null }, now)).toContain(
      "at 14:30 (UTC)",
    );
  });
});
