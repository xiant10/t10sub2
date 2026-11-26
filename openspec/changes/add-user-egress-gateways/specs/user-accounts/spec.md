## Purpose

Let console users add accounts they own, pinned to their gateway, and share them by consent.

## ADDED Requirements

### Requirement: Owned accounts
A user MUST be able to add, change and remove only their own accounts, and MUST NOT gain admin permissions. Provider tokens MUST NOT be returned to the browser.

#### Scenario: Add an account
- **WHEN** a user completes provider sign-in for a gateway they own
- **THEN** sub2api MUST create the account, linked to that gateway and private to that user

#### Scenario: Gateway of another user
- **WHEN** the request names a gateway the user does not own
- **THEN** it MUST be refused and nothing MUST be sent to the provider

### Requirement: Never around the gateway
Sign-in, token refresh and calls of an owned account MUST use its gateway. If it is unavailable they MUST fail.

#### Scenario: Offline during sign-in
- **WHEN** the gateway is offline or its proxy record cannot be read
- **THEN** the code exchange MUST fail without contacting the provider

#### Scenario: Custom base URL
- **WHEN** a user submits an API key with a non-official base URL
- **THEN** it MUST be refused

### Requirement: Sharing by consent
Accounts MUST be private by default. Only the owner MUST be able to share one, only if its type is marked shareable, and the consent MUST be recorded with user, time and terms version.

#### Scenario: Private account
- **WHEN** another user's request is scheduled
- **THEN** a private account MUST NOT be selected

#### Scenario: Not shareable
- **WHEN** an owner tries to share an OAuth or setup-token account
- **THEN** it MUST be refused

#### Scenario: Withdraw
- **WHEN** the owner withdraws sharing
- **THEN** no new shared request MUST use the account, and running ones MAY finish

#### Scenario: Reserved slots
- **WHEN** shared use reaches the owner's shared limit
- **THEN** the remaining slots MUST stay available to the owner

### Requirement: Credentials at rest
Provider secrets MUST be encrypted in the database.

#### Scenario: Database dump
- **WHEN** the accounts table is read without the encryption key
- **THEN** no usable token or API key MUST be visible
