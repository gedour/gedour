import { act, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, describe, expect, it, vi } from "vitest";

import * as channels from "@/lib/channels";
import { ME, mockApi } from "@/test/api";
import { renderApp } from "@/test/render";
import { lastCall, problem } from "@/test/watches";
import type { Me } from "@/types/api";

const setup = (me: Me, patch: (body: { reminder: Me["reminder"] }) => Response) => {
  const fn = mockApi({
    "/api/v1/me": (_: URL, init?: RequestInit) =>
      init?.method === "PATCH"
        ? patch(JSON.parse(String(init.body)) as { reminder: Me["reminder"] })
        : Response.json(me),
  });
  renderApp("/settings", me);
  return { fn, form: screen.getByRole("form", { name: "Expiry reminders" }) };
};

// 023-AC47
describe("SettingsPage reminders", () => {
  afterEach(() => vi.restoreAllMocks());

  it("suggests the browser's zone until one is saved, then keeps the saved one", async () => {
    vi.spyOn(channels, "browserTimeZone").mockReturnValue("America/Toronto");
    const { fn, form } = setup(ME, (b) => Response.json({ reminder: b.reminder }));
    const zone = within(form).getByLabelText("Time zone");
    expect(within(form).getByLabelText("Time")).toHaveValue("14:30");
    expect(zone).toHaveValue("America/Toronto");
    expect(form).toHaveTextContent("Until you save, reminders use UTC.");
    await userEvent.clear(zone);
    await userEvent.type(zone, "Europe/Paris");
    await userEvent.click(within(form).getByRole("button", { name: "Save" }));
    expect(await screen.findByText("Saved the reminder time")).toBeInTheDocument();
    expect(lastCall(fn, "/api/v1/me", "PATCH")?.body).toEqual({
      reminder: { time: "14:30", tz: "Europe/Paris" },
    });
    const saved = screen.getByRole("form", { name: "Expiry reminders" });
    expect(saved).toHaveTextContent("The time is local to this zone.");
    expect(within(saved).getByLabelText("Time zone")).toHaveValue("Europe/Paris");
  });

  it("shows a time saved in another tab", async () => {
    let me: Me = ME;
    mockApi({ "/api/v1/me": () => Response.json(me) });
    const { client } = renderApp("/settings", ME);
    me = { ...ME, reminder: { time: "08:00", tz: "Asia/Tokyo" } };
    await act(() => client.refetchQueries({ queryKey: ["me"] }));
    await waitFor(() => expect(screen.getByLabelText("Time zone")).toHaveValue("Asia/Tokyo"));
    expect(screen.getByLabelText("Time")).toHaveValue("08:00");
  });

  it("shows the server's refusal under its field", async () => {
    const { form } = setup({ ...ME, reminder: { time: "08:00", tz: "Mars/Olympus" } }, () =>
      problem(400, "invalid settings", [
        { location: "body.reminder.tz", message: "an IANA time zone, e.g. Europe/Paris" },
      ]),
    );
    await userEvent.click(within(form).getByRole("button", { name: "Save" }));
    expect(await within(form).findByText("an IANA time zone, e.g. Europe/Paris")).toBeVisible();
    expect(within(form).getByLabelText("Time zone")).toBeInvalid();
    expect(within(form).queryByRole("alert")).not.toBeInTheDocument();
  });
});
