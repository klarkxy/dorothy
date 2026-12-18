/**
 * Dorothy Optional Thin TS Bridge Type Contract (Protocol v1.0)
 *
 * Design reference: plan/p2-app-runtime/ts-bridge.md & Issue #19 (P2-17).
 *
 * External pages do NOT require this contract or any SDK to display inside
 * Dorothy's side container. Only pages explicitly granted specific capabilities
 * by the host receive `window.__dorothyBridge`. All requests are re-validated
 * host-side by `(view_id, nav_epoch, origin, channel_token)`.
 */

export type DorothyBridgeProtocolVersion = "1.0";

export type DorothyBridgeMethod =
  | "bridge.handshake"
  | "ui.getTheme"
  | "ui.openApp"
  | "tools.call"
  | "context.provide"
  | "chat.attach";

export type DorothyBridgeStatus =
  | "ok"
  | "capability_unavailable"
  | "denied"
  | "stale_target"
  | "timeout"
  | "unknown_outcome"
  | "payload_too_large"
  | "duplicate_skipped"
  | "invalid_request";

export interface BridgeRequestEnvelope<TParams = Record<string, unknown>> {
  protocol_version: DorothyBridgeProtocolVersion;
  request_id: string;
  view_id: string;
  nav_epoch: number;
  origin: string;
  channel_token: string;
  method: DorothyBridgeMethod;
  params?: TParams;
  standard_request_id?: string;
}

export interface BridgeResponseEnvelope<TData = unknown> {
  protocol_version: DorothyBridgeProtocolVersion;
  request_id: string;
  view_id?: string;
  nav_epoch?: number;
  status: DorothyBridgeStatus;
  code?: string;
  error?: string;
  data?: TData;
  /** Always false: TS Bridge requests never implicitly wake the Agent. */
  woke_model: false;
}

export interface BridgeHandshakeInfo {
  protocol_version: DorothyBridgeProtocolVersion;
  view_id: string;
  nav_epoch: number;
  origin: string;
  granted_methods: Exclude<DorothyBridgeMethod, "bridge.handshake">[];
  max_request_bytes: number;
  max_response_bytes: number;
  timeout_ms: number;
}

export interface BridgeThemeInfo {
  theme: string;
  dark: boolean;
  font_size: number;
  font_family: string;
}

export interface BridgeOpenAppParams {
  target_app_id: string;
  object_ref?: string;
  params?: Record<string, string>;
}

export interface BridgeToolCallParams {
  connection: string;
  operation: string;
  input?: Record<string, unknown>;
  object_ref?: string;
  expected_revision?: string;
  standard_request_id?: string;
}

export interface BridgeChatAttachParams {
  id?: string;
  title?: string;
  preview?: string;
  content: string;
  object_ref?: string;
}

export interface ContextProvideSummaryRequest {
  kind: "summary";
}

export interface ContextProvideSelectionRequest {
  kind: "selection";
  object: string;
  revision: string;
  selection: string;
}

export type ContextProvideRequest =
  | ContextProvideSummaryRequest
  | ContextProvideSelectionRequest;

export type ContextProvideResponse =
  | {
      status: "ok";
      object?: string;
      revision?: string;
      selection?: string;
      dirty?: boolean;
      text?: string;
    }
  | { status: "unavailable" | "unsupported" | "stale" };

export type ContextProvideHandler = (
  request: ContextProvideRequest,
) => Promise<ContextProvideResponse> | ContextProvideResponse;

export interface DorothyBridge {
  readonly protocolVersion: DorothyBridgeProtocolVersion;
  readonly viewId: string;
  readonly navEpoch: number;
  readonly origin: string;
  hasCapability(method: Exclude<DorothyBridgeMethod, "bridge.handshake">): boolean;
  handshake(requestId?: string): string;
  readonly ui: {
    getTheme(requestId?: string): string;
    openApp(
      targetAppId: string,
      params?: Record<string, string>,
      requestId?: string,
    ): string;
  };
  readonly tools: {
    call(
      connection: string,
      operation: string,
      input?: Record<string, unknown>,
      opts?: {
        objectRef?: string;
        expectedRevision?: string;
        standardRequestId?: string;
        requestId?: string;
      },
    ): string;
  };
  readonly chat: {
    attach(content: BridgeChatAttachParams, requestId?: string): string;
  };
}

declare global {
  interface Window {
    readonly __dorothyBridge?: DorothyBridge;
  }
}
