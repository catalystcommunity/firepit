import { fireEvent, render, screen, waitFor, within } from "@solidjs/testing-library";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { UserProfile } from "~/gen/types.gen";

const { access, user } = vi.hoisted(() => ({
  access: {
    listDenyRules: vi.fn(),
    addDenyRule: vi.fn(),
    removeDenyRule: vi.fn(),
    listClaimRules: vi.fn(),
    setClaimRule: vi.fn(),
    removeClaimRule: vi.fn(),
    listUsers: vi.fn(),
    setAdmin: vi.fn(),
  },
  user: { current: null as UserProfile | null },
}));

vi.mock("~/lib/api", () => ({ api: { access } }));
vi.mock("~/lib/session", () => ({ useSession: () => ({ user: () => user.current, loading: () => false }) }));
vi.mock("@solidjs/router", () => ({
  A: () => null,
  Navigate: (props: { href: string }) => <p>redirect {props.href}</p>,
}));

const { default: AccessAdminPage } = await import("./AccessAdminPage");

const profile = (id: string, handle: string, roles: string[]): UserProfile => ({
  id, handle, roles, displayName: handle, linkkeysDomain: "example.com", kind: "human", createdAt: new Date(0),
});

beforeEach(() => {
  vi.resetAllMocks();
  user.current = profile("A", "ada", ["admin"]);
  access.listDenyRules.mockResolvedValue({ rules: [] });
  access.listClaimRules.mockResolvedValue({ rules: [] });
  access.listUsers.mockResolvedValue({
    users: [
      { profile: user.current, linkkeysUserId: "lk-ada", denied: false },
      { profile: profile("B", "bob", []), linkkeysUserId: "lk-bob", denied: false },
    ],
  });
  vi.stubGlobal("confirm", () => true);
});
afterEach(() => vi.unstubAllGlobals());

describe("AccessAdminPage", () => {
  it("does not call administrator operations for other people", () => {
    user.current = profile("B", "bob", []);
    render(() => <AccessAdminPage />);
    expect(screen.getByText("redirect /")).toBeInTheDocument();
    expect(access.listUsers).not.toHaveBeenCalled();
  });

  it("bans a person by their stable identity, and never offers it for yourself", async () => {
    access.addDenyRule.mockResolvedValue({});
    render(() => <AccessAdminPage />);
    const row = (await screen.findByText("lk-bob@example.com")).closest("li")!;
    expect(within(screen.getByText("lk-ada@example.com").closest("li")!).queryByRole("button")).toBeNull();
    fireEvent.click(within(row).getByRole("button", { name: "Ban" }));
    await waitFor(() => expect(access.addDenyRule).toHaveBeenCalledWith({ pattern: "lk-bob@example.com", reason: "@bob" }));
    await waitFor(() => expect(access.listDenyRules).toHaveBeenCalledTimes(2));
  });

  it("saves a claim rule with its trusted signers", async () => {
    access.setClaimRule.mockResolvedValue({});
    render(() => <AccessAdminPage />);
    fireEvent.input(screen.getByLabelText("Claim type"), { target: { value: "age_over_21" } });
    fireEvent.input(screen.getByLabelText("Expected value (optional)"), { target: { value: "true" } });
    fireEvent.click(screen.getByLabelText("Also trust the person's own domain"));
    expect(screen.getByRole("button", { name: "Save rule" })).toBeDisabled();
    fireEvent.input(screen.getByLabelText("Trusted signers"), { target: { value: "gov.example, school.example" } });
    fireEvent.click(screen.getByRole("button", { name: "Save rule" }));
    await waitFor(() =>
      expect(access.setClaimRule).toHaveBeenCalledWith({
        claimType: "age_over_21", expectedValue: "true", trustHomeDomain: false, trustedSigners: ["gov.example", "school.example"],
      }),
    );
  });

  it("shows why a rule was refused and keeps what was typed", async () => {
    access.addDenyRule.mockRejectedValue(new Error("this pattern matches the administrator @ada"));
    render(() => <AccessAdminPage />);
    const field = screen.getByLabelText("Domain or pattern");
    fireEvent.input(field, { target: { value: "example.com" } });
    fireEvent.click(screen.getByRole("button", { name: "Deny" }));
    expect(await screen.findByRole("alert")).toHaveTextContent("matches the administrator @ada");
    expect(field).toHaveValue("example.com");
  });
});
