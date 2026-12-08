import { Locator, Page } from "@playwright/test";
import { BasePage } from "../../../core/pages/base.page";

/** Page object for /workspace/agent-gateway and its registration sheet. */
export class AgentGatewayPage extends BasePage {
  readonly createButton: Locator;
  readonly callerHeadersToggle: Locator;
  readonly allowedCallerHeadersInput: Locator;
  readonly deniedCallerHeadersInput: Locator;
  readonly callerHeadersCookieWarning: Locator;
  readonly saveButton: Locator;
  readonly manualAuthSwitch: Locator;
  readonly runtimeAuthTypeSelect: Locator;
  readonly idpClientIdInput: Locator;
  readonly idpClientIdError: Locator;

  constructor(page: Page) {
    super(page);
    this.createButton = page.getByTestId("create-agent-btn").first();
    this.callerHeadersToggle = page.getByTestId("agent-caller-headers-toggle");
    this.allowedCallerHeadersInput = page.getByTestId("agent-allowed-caller-headers-input");
    this.deniedCallerHeadersInput = page.getByTestId("agent-denied-caller-headers-input");
    this.callerHeadersCookieWarning = page.getByTestId("agent-caller-headers-cookie-warning");
    this.saveButton = page.getByTestId("agent-save-button");
    this.manualAuthSwitch = page.getByTestId("agent-manual-auth-switch");
    this.runtimeAuthTypeSelect = page.getByTestId("agent-runtime-auth-type-select");
    this.idpClientIdInput = page.getByTestId("agent-idp-client-id-input");
    this.idpClientIdError = page.getByTestId("agent-idp-client-id-error");
  }

  async goto(): Promise<void> {
    await this.page.goto("/workspace/agent-gateway");
  }

  /** An option of the runtime authentication type picker, once it is open. */
  runtimeAuthTypeOption(type: string): Locator {
    return this.page.getByTestId(`agent-runtime-auth-type-option-${type}`);
  }

  /** Opens the edit sheet of a listed agent. */
  async editAgent(name: string): Promise<void> {
    await this.page.getByTestId(`agent-actions-${name}-btn`).click();
    await this.page.getByTestId(`agent-edit-${name}-menu-item`).click();
  }
}

/** Page object for /workspace/agent-gateway/connections. */
export class AgentConnectionsPage extends BasePage {
  readonly table: Locator;
  readonly emptyState: Locator;
  readonly completedAlert: Locator;
  readonly errorAlert: Locator;

  constructor(page: Page) {
    super(page);
    this.table = page.getByTestId("agent-connections-table");
    this.emptyState = page.getByTestId("agent-connections-empty");
    this.completedAlert = page.getByTestId("agent-connections-completed-alert");
    this.errorAlert = page.getByTestId("agent-connections-error-alert");
  }

  /** Opens the page directly, with the query string the OAuth callback redirects back with. */
  async goto(query = ""): Promise<void> {
    await this.page.goto(`/workspace/agent-gateway/connections${query}`);
  }
}
