## Purpose

Let console users run and manage their own gateways.

## ADDED Requirements

### Requirement: Self-service enrolment
A logged-in user MUST be able to create a single-use token that expires in 10 minutes. Enrolling with it MUST create a gateway owned by that user and its proxy record, without operator action or restart.

#### Scenario: Enrol
- **WHEN** a user runs the join command with a valid token
- **THEN** the gateway MUST appear online in that user's list with its exit IP

#### Scenario: Reused or expired token
- **WHEN** the token was used or has expired
- **THEN** enrolment MUST fail and nothing MUST be created

### Requirement: Owner isolation
A user MUST see, change and revoke only their own gateways. Proxy passwords MUST NOT be returned to users.

#### Scenario: Another user's gateway
- **WHEN** a user requests a gateway they do not own
- **THEN** the answer MUST be 404

### Requirement: Capacity
The sum of concurrency over the accounts linked to a gateway MUST NOT exceed its capacity.

#### Scenario: Over capacity
- **WHEN** linking an account or raising its concurrency would exceed the capacity
- **THEN** the change MUST be refused with the remaining capacity
