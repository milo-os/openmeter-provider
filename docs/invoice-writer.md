# Invoice Writer

OpenMeter works out each invoice: its lines, usage, discounts and periods.
On its own, its Stripe app then writes the invoice to Stripe. For an
account on the invoice writer, stripe-provider writes it instead, line by
line, through a `StripeInvoice`. Each line is the pricing's own Stripe
Product, has its own tax code, service period and discount, and staff
charges carry their notes.

stripe-provider's side is in
[`docs/architecture/invoicing.md`](https://github.com/milo-os/stripe-provider/blob/main/docs/architecture/invoicing.md).
This is openmeter-provider's side.

- [Turning It On](#turning-it-on)
- [Moving an Account](#moving-an-account)
- [An Invoice, Step by Step](#an-invoice-step-by-step)
- [Lines](#lines)
- [Payment](#payment)
- [Invoice Detail](#invoice-detail)
- [The Account Ledger](#the-account-ledger)
- [When an Invoice Is Held](#when-an-invoice-is-held)
- [What Stays the Same](#what-stays-the-same)
- [Limits](#limits)

## Turning It On

```yaml
invoiceWriter:
  # Unset: every account.
  accountSelector:
    matchLabels:
      billing.miloapis.com/invoice-writer: "true"
  # The ServicePricing a charge staff add without a catalog item is billed
  # under, and a charge draft's preview prices such a line under.
  customChargePricing: custom-charge
  # appName: Datum invoice writer
```

With `invoiceWriter` set, the provider installs OpenMeter's Custom Invoicing
app, called `appName`, the first time it reconciles a covered account. It
turns on both of the app's sync hooks before any profile uses it. Without
them, OpenMeter would issue invoices without waiting for us.

stripe-provider must be running with its invoice writer, and each Stripe
webhook endpoint subscribed to the invoice events its README lists.

## Moving an Account

OpenMeter can't change the apps on a billing profile. So a covered account
gets a second profile of its own, on the Custom Invoicing app, tagged in
its metadata with `invoicingApp: <app id>`. The provider then points the
account's customer at it. The account's first profile, on the default
profile's apps, is kept, because its invoices still reference it. An
account that stops being covered goes back to that first profile.

The move takes effect from the next invoice OpenMeter cuts. Usage not yet
invoiced moves with it. Invoices already cut, draft or issued, stay on the
app they were cut with, and the writer leaves them alone.

Once the account's customer is on the new profile, the provider sets the
account's `InvoiceWriterReady` condition to True. billing only accepts
charges from staff on accounts where it is. An account moved back gets
`InvoiceWriterReady=False`.

### Accounts That Can't Pay

OpenMeter's Stripe app refuses to subscribe a customer with no Stripe
details, which held back every account without a card or payment terms.
The Custom Invoicing app subscribes anyone. So the provider makes the
check itself, whatever app invoices the account: it subscribes an account
once it has a usable default card or payment terms.

- A card counts once billing reports the account `PaymentReady`.
- Payment terms count as soon as billing publishes the active
  arrangement on `status.paymentArrangement`, card or no card.
- Terms that haven't started yet count for a contract, which usually
  starts with its terms, so the contract isn't started late waiting for
  billing to see them start. Without a contract the account waits for
  its terms to start.

Until then the account's entitlement reports
`OpenMeterSubscriptionSynced=False` with reason `CustomerBillingNotReady`
and billing's reason, and it's subscribed as soon as billing updates the
account.

An account that's already subscribed keeps its subscription when it
can't pay any more, for example when its card expires. Its plan changes
and migrations still go through, as they did under the Stripe app.

## An Invoice, Step by Step

With both hooks on, an OpenMeter invoice stops twice on its way to being
issued. The provider lists a covered account's invoices in either stop on
every reconcile. That is every minute while one is waiting, and again
whenever stripe-provider updates one of the account's `StripeInvoice`s or
one of its charges goes on an invoice now, so a charge's invoice is picked
up as soon as OpenMeter makes it.

| OpenMeter | The provider | stripe-provider |
|---|---|---|
| `draft.syncing` | Builds the lines and creates `StripeInvoice` `openmeter-<invoice id>` with `purpose: Invoice` and `source: {system: OpenMeter, invoiceId}`. | Writes the Stripe draft, then reports `Synced`. |
| | Once `Synced` is True for the current lines, and Stripe's total before tax agrees with OpenMeter's, calls `draft/synchronized` with the Stripe invoice id and each line's invoice item id. | |
| `issuing.syncing` | Compares the totals again, since late usage can change the lines after the draft step, then sets `spec.finalize`. | Finalizes the Stripe invoice. Stripe charges the card or sends the invoice. |
| | Once `Finalized` is True, calls `issuing/synchronized` with Stripe's invoice number. | |
| `payment_processing` and on | Passes payment changes on (see [Payment](#payment)). | Reads the invoice's state from Stripe. |

A draft with nothing to bill is deleted. Stripe needs at least one line,
and nothing is owed.

## Lines

Each of the account's contract and usage lines becomes one Stripe line per
detailed line OpenMeter worked out for it. That is one for a fee, and one
per billed tier of usage.

| `StripeInvoiceLine` | From |
|---|---|
| `key` | The detailed line's id |
| `description` | The detailed line's name |
| `servicePricingRef` | The ServicePricing the rate card's description names (`ServicePricing <name> …`, written by the Offer mapping) |
| `quantity`, `unitAmount` | OpenMeter's, when they multiply out to its amount to the cent. Otherwise 1 × the amount, as for a prorated fee. |
| `amount` | OpenMeter's amount before discounts |
| `period` | OpenMeter's period, its end made inclusive. A one-time contract fee with a supply date (`status.contract`'s `servicePeriod`) has that instead, from the start of its first day to the end of its last. |
| `tax.code` | The detailed line's Stripe tax code, else its line's |
| `discountPercent` | The rate card's percentage discount. OpenMeter records it on each detailed line as an amount discount with reason `ratecard_percentage`. A maximum-spend discount, or two different percentages on one line, holds the invoice. |

A charge staff added becomes one line from its `Charge`, as billing's
[staff charges design](https://github.com/milo-os/billing/blob/main/docs/enhancements/staff-charges.md#from-charge-to-stripe-line)
describes:
- its description, quantity, unit price, tax, discount and note;
- its pricing, or `customChargePricing` for a charge with no catalog item;
- its namespace/name, UID and who added it, and its `pricingUnit` as
  `datum_pricing_unit` when set, in the line's metadata. None of these is
  printed.

The line's amount is the charge's quantity × unit price, rounded to the
cent half away from zero, as billing rounds it. A unit price can have up to
12 decimal places: 192 × 26.480729 bills 5084.30.

A contract the account moved onto after it started has a catch-up line per
recurring fee (`datum_contract_catch_up`): the days from the contract's start
to its subscription's, sized so the two charge the fee's first period from
the contract's start. The provider starts such a subscription a little late,
so the catch-up is due, and invoiced, with the fee's first period:

- When the fee's first-period line is on the invoice and runs on from the
  catch-up, and neither is discounted, the catch-up is folded into it: one
  line for the fee from the contract's start, 1 × the two amounts together.
- Otherwise the catch-up is a line of its own under the fee's pricing, its
  amount before the fee's discount (`datum_amount_before_discount`) with the
  discount (`datum_discount_percent`) put back, as for a charge. Folding a
  discounted line could round its discount a cent away from OpenMeter's
  total, which holds the invoice.

### Due Date

A charge invoiced now can set `spec.daysUntilDue`, its own due date in
place of the account's payment-terms net days. When charges on a real
invoice (`purpose: Invoice`, never a preview) set it, the provider puts it
on the `StripeInvoice` as `spec.daysUntilDue`, and stripe-provider gives
the sent invoice that many days to pay. With none set it's left out, and
the account's net days apply.

Every line on the invoice has to agree. Billing has the charges invoiced
together give the same days, and only lets a charge invoiced now, on an
invoice of its own, set them. If the lines still disagree (two charges with
different days, or a charge with its own days beside lines due by the
account's payment terms), the provider doesn't pick one: choosing either
would ask the customer to pay some lines earlier, or later, than staff set.
The invoice is held, unwritten or unfinalized, with an event naming each
line's due date, until the charges are corrected.

The days are written with the lines, before the invoice is marked to
finalize. A change to them afterwards holds the invoice, as a change to
its lines does.

Before telling OpenMeter the draft is written, the provider checks Stripe's
subtotal less discounts against OpenMeter's amount less discounts. Tax
isn't compared: Custom Invoicing works out none, and Stripe Tax does.

## Payment

OpenMeter learns nothing from Stripe for these invoices, so the provider
tells it, from the `StripeInvoice`'s state:

| `StripeInvoice` | OpenMeter trigger |
|---|---|
| `Paid` | `paid` |
| `Void` | `void` |
| `Uncollectible` | `payment_uncollectible` |
| `Open`, past its due date | `payment_overdue` |
| `Open`, `PaymentFailed` True | `payment_failed` |

Each trigger is sent once. The last one sent is recorded in the
`openmeter.miloapis.com/payment-trigger` annotation. A trigger OpenMeter
refuses from the invoice's current state is reported in a Warning event and
not sent again.

The projected `Invoice` takes its total from Stripe once the invoice is
issued there. OpenMeter's total leaves out tax for these invoices. Amounts
paid and due, the due date, number and link come from Stripe, as before.

## Invoice Detail

Billing's
[invoice detail and ledger design](https://github.com/milo-os/billing/blob/main/docs/enhancements/invoice-detail-and-ledger.md)
adds an invoice's dates, amounts, lines, tax, payments, credit notes,
refunds and chargebacks to `Invoice.status`. For an invoice the writer made, all of it comes from the
invoice's `StripeInvoice`, which stripe-provider keeps current with Stripe.
The provider reads the account's `StripeInvoice`s once per reconcile, from
its cache, and calls Stripe for none of this.

| `Invoice.status` | From the `StripeInvoice` |
|---|---|
| `issuedAt` | `status.finalizedAt` |
| `voidedAt`, `voidReason` | `status.voidedAt` and `Voided` when `status.state` is `Void`; `status.markedUncollectibleAt` and `Uncollectible` when it's `Uncollectible`. Both are set only while the invoice's phase is `Void`, and cleared if a written-off invoice is paid after all. |
| `subtotal`, `discount`, `tax` | `status.subtotal`, `status.discount`, `status.tax` |
| `total` | `status.total`, which is the same number the provider reads from Stripe itself |
| `startingBalance` | `status.startingBalance`, left unset when it's zero |
| `taxes[]` | `status.taxes[]`. Stripe's `taxabilityReason` becomes billing's `reason` through one table, `invoiceTaxReasons`. A reason that isn't in the table is `Unknown`. |
| `payments[]` | `status.payments[]`, oldest first, each with its `reference` |
| `creditNotes[]` | `status.creditNotes[]`, voided ones included |
| `refunds[]` | `status.refunds[]`, with the `paymentId` and `creditNoteId` each belongs to |
| `disputes[]` | `status.disputes[]`: chargebacks, and inquiries that may become one |
| `lines[]` | `spec.lines[]`, in order, each joined with the `status.lines[]` entry that has the same key |

A value billing's schema would refuse, such as a country that isn't two
letters, is left off instead of written. One bad value must not stop the
invoice's phase and amounts from being saved.

### Lines

| `InvoiceLine` | From |
|---|---|
| `key`, `description`, `quantity`, `unitAmount` | The spec line |
| `period` | The spec line's. Left off when it's an instant, as for a charge with no service period. |
| `amount` | The status line's `amount` less its `discount`. A `StripeInvoice` line's amount is before discounts and tax, in spec and in status. Billing's is after discounts and before tax. |
| `discount`, `tax` | The status line |
| `taxCode` | The status line's `taxCode`, else the spec line's own `tax.code`. stripe-provider records the code when it writes the line, so an invoice finalized before it did has only the lines' own overrides. |
| `source` | See below |

Lines are all or nothing. If Stripe's amounts for any line are missing, the
lines already on the `Invoice` stay as they are.

A line's `source` says what it bills. It's worked out from what the writer
had when it built the line, and nothing is added to the line for it. A
line's metadata goes to Stripe, and a finalized `StripeInvoice`'s lines
can't change.

| `source.type` | How it's known | `servicePricingRef` | `chargeRef` |
|---|---|---|---|
| `Charge` | The line's metadata names its `Charge` (`charge: <namespace>/<name>`), which the writer sets on every charge line. | The line's pricing, unless it's `customChargePricing`, which stands in for a charge with no pricing. | The `Charge`, when it's in the invoice's namespace |
| `Fee` | The line's metadata names the OpenMeter line it came from (`om_line`), and that line's rate card has a flat price. The Offer mapping gives a `OneTime` or `Recurring` pricing a flat price. | The line's pricing | |
| `Usage` | The same OpenMeter line has any other price (unit, tiered), or no price and a feature. The Offer mapping gives a `Usage` pricing a unit or tiered price on a feature. | The line's pricing | |

The OpenMeter line is read from the invoice list the projection already
makes. A line whose OpenMeter line isn't on the invoice gets no `source`.

### Payments

stripe-provider lists one entry per Stripe invoice payment. A charge that
fails and then succeeds on a retry is one entry that goes from `Failed` to
`Succeeded`. Two entries are two payments, such as an invoice paid in two
parts.

`method.paymentMethodRef` names the account's `PaymentMethod` when the
payment's Stripe payment method is the one behind it. The link is the
`StripePaymentMethod`: `spec.paymentMethodRef` names the `PaymentMethod`
and `status.stripePaymentMethodId` the Stripe payment method. The provider
lists the namespace's `PaymentMethod`s and `StripePaymentMethod`s once per
reconcile, from its cache, and only when a payment names a Stripe payment
method. A bank transfer, an out-of-band payment, or a card the account has
since removed has no reference.

`reference` is what the payer quoted: the reference on the bank transfer
that funded a `BankTransfer` payment, or the one staff gave when they
recorded an `OutOfBand` payment. Finance matches it to a bank statement.

### Credit Notes, Refunds and Chargebacks

These are copied as stripe-provider reports them. It uses billing's own
words for a status and a reason, so nothing is translated. A reason billing
doesn't have becomes `Other`.

- A credit note keeps its `number`, `amount`, `reason` and `memo`. A voided
  one stays listed, with `voidedAt`, because the ledger takes it off again.
- A refund names its payment and, when it came with one, its credit note.
  A refund with no `creditNoteId` leaves the invoice charged in full in
  Stripe. Billing's ledger then takes the refund off the invoice itself.
- A credit note settled outside Stripe is listed by stripe-provider as a
  refund with that credit note's id, so the money that left shows.
- A dispute's `reason` is the bank's, in Stripe's words. It's a display
  string.

None of these changes the invoice's phase or `amountPaid`. Stripe still has
a refunded invoice as paid, and so does the `Invoice`. None of them records
an activity event of its own.

### Invoices the Writer Didn't Make

An invoice written by OpenMeter's Stripe app, or created in Stripe by
staff, has no `StripeInvoice`. It gets what's already read for it, and no
`lines`, `taxes`, `payments`, `creditNotes`, `refunds` or `disputes`.
Billing's ledger takes its `amountPaid` at `paidAt` as its one payment. A
refund or a chargeback on one of these invoices isn't shown.

| `Invoice.status` | An OpenMeter invoice | An invoice created in Stripe |
|---|---|---|
| `issuedAt` | OpenMeter's `issuedAt`, else Stripe's `finalized_at` | Stripe's `finalized_at` |
| `voidedAt` | Stripe's `voided_at` or `marked_uncollectible_at`, else OpenMeter's `voidedAt` | Stripe's `voided_at` or `marked_uncollectible_at` |
| `voidReason` | `Uncollectible` when OpenMeter says so, else `Voided` | `Uncollectible` when Stripe says so, else `Voided` |
| `subtotal`, `discount` | OpenMeter's amount plus charges, and its discounts, as its total is | Stripe's total before tax plus its discounts, and its discounts |
| `tax` | OpenMeter's, left unset when it's zero | Stripe's total less its total before tax |
| `startingBalance` | Stripe's, left unset when it's zero | The same |

Stripe's values come from the list of the customer's invoices the provider
already reads. Nothing is fetched per invoice.

### Events

The `Invoice`'s activity events are recorded as before. Events for issue,
payment, part payment, past due, void and write-off come from the change in
`status`, and a failed attempt is counted from Stripe's `attempt_count` and
recorded once in the `openmeter.miloapis.com/paymentAttemptsReported`
annotation.

What changes is where a failed attempt's reason comes from. When the
`StripeInvoice`'s newest payment is `Failed`, and the `Invoice` doesn't
hold that same failure yet, its `failureReason` is used and Stripe isn't
asked. The provider still reads the PaymentIntent from Stripe when:
- the invoice has no `StripeInvoice`;
- the newest payment is `Pending`. stripe-provider reports a payment that's
  still processing and one waiting on the card holder (3-D Secure) the same
  way, and only the PaymentIntent tells them apart;
- the `Invoice` already holds the failure. Either stripe-provider hasn't
  caught up with the new attempt, or the attempt failed again without a new
  charge.

## The Account Ledger

`BillingAccountLedger` (`usage.billing.miloapis.com/v1alpha1`) lists what
changed an account's balance: invoices, payments, credit, credit notes,
refunds, chargebacks, changes to the customer's balance, voids and
write-offs. It also splits what's owed by how overdue it is. The usage API
server serves it next to `UsageQuery`, read-only:

```
GET /apis/usage.billing.miloapis.com/v1alpha1/namespaces/organization-<org>/billingaccountledgers/<billing account>
GET /apis/usage.billing.miloapis.com/v1alpha1/namespaces/organization-<org>/billingaccountledgers
```

The server lists the namespace's `Invoice`s once, from its cache, groups
them by `spec.billingAccountRef.name`, reads the account's
`StripeCustomer`, and returns billing's `ledger.Build` for the account, or
for each account of the namespace. The rules are billing's, in
`api/usage/ledger`. Nothing is stored.

### The Customer's Balance

Stripe holds a balance for each customer outside any invoice: credit staff
gave, an overpayment, or an invoice too small to charge. stripe-provider
reports it on the account's `StripeCustomer`, as `status.balance` and
`status.balanceTransactions`. The server passes both to `ledger.Build`:

- `status.balance` is the ledger's `customerBalance`, and part of its
  balance check. It's left out when the account has no `StripeCustomer`,
  when stripe-provider hasn't reported a balance yet, or when the
  `StripeCustomer` belongs to an earlier account of the same name.
- Each balance transaction becomes an entry or is left out, by Stripe's
  type:

| Stripe's type | In the ledger |
|---|---|
| `adjustment`, `initial`, `migration` | `BalanceAdjustment` |
| `invoice_overpaid` | `Overpayment`, naming the `Invoice` projected from that Stripe invoice |
| `applied_to_invoice`, `unapplied_from_invoice` | Left out. The invoice's `amountDue` already counts balance used on it. |
| `invoice_too_small`, `invoice_too_large` | Left out. The invoice is an entry, and what Stripe couldn't charge is in the balance. |
| `credit_note` | Left out. The credit note is on its invoice. |
| Any other type | `BalanceAdjustment`, so money Stripe moves is never missing |

Amounts keep Stripe's sign, which is the ledger's: positive adds to what
the customer owes, negative is credit.

With the balance in the check, an invoice Stripe took credit off, or one it
carried to the next invoice, no longer shows as a `balanceMismatch`.
stripe-provider keeps the newest 100 balance transactions, so an account
with more than that can still show one.

- A GET for a billing account that doesn't exist is `NotFound`. An account
  with no invoices has an empty ledger.
- A request made in an organization reads only that organization's
  namespace. One made on the platform, which Milo only authorizes for
  staff, reads any namespace. One made in a project is refused.
- A list has to name a namespace, unless it's made in an organization.
- There's no watch.

Milo's side is in billing: the `ProtectedResource`, the
`billingaccountledgers.get` and `.list` permissions on the Billing Viewer
role, and the `DiscoveryContextPolicy` entry. The server's own identity in
Milo needs to list and watch `invoices` and `stripecustomers`, besides the
`billingaccounts`, `meterdefinitions` and `projects` it already reads.

## When an Invoice Is Held

When the provider can't write an invoice, or won't move it on, it emits an
`InvoiceWriterHeld` Warning event on the account saying why. It emits one
again only if the reason changes. Causes:
- a line whose rate card doesn't name its pricing;
- a charge that no longer exists;
- a charge with no catalog item, and no `customChargePricing` set;
- a discount Stripe can't express;
- Stripe's total differing from OpenMeter's;
- more than 250 lines;
- lines, or its charges' due days, changed after the invoice was marked to
  finalize;
- a `StripeInvoice` CRD from before `spec.daysUntilDue`, which drops a
  charge's due days: stripe-provider has to be updated first.

Events expire, so each account also has two gauges to alert on, set on
every reconcile:
- `openmeter_provider_invoice_writer_held_invoices`: invoices held now;
- `openmeter_provider_invoice_writer_stuck_invoices`: invoices that have
  waited on a hook for more than an hour.

Both are labelled `resource_namespace` and `resource_name`, the account's.

Nothing in OpenMeter times out a hook. An invoice in `draft.syncing` can
only be deleted, and one in `issuing.syncing` can't be voided or deleted.
So the provider also warns about any invoice that has waited on a hook for
more than an hour.

The gauges only move while the provider reconciles. Two things keep it
doing so when its connection to Milo stalls: every reconcile is cancelled
and retried after 10 minutes, and each replica asks Milo for a namespace
every 20 seconds and fails its liveness probe once Milo has gone unanswered
for 2 minutes, so the kubelet restarts it. The leader's Lease is on the
local cluster, so a replica that has lost Milo would otherwise stay leader
and write nothing.

## What Stays the Same

- The `Invoice` projection still matches each OpenMeter invoice to its
  Stripe invoice through the external id. The draft sync now sets that id.
- Stripe-only invoices are still told apart by the `om_invoice_id`
  metadata, which stripe-provider writes from `spec.source`.
- Accounts not covered stay on OpenMeter's Stripe app, untouched. For a
  covered account the provider skips OpenMeter's Stripe customer data,
  which only that app uses.

## Limits

- **The move isn't timed to a billing period.** Usage not yet invoiced
  moves to the new app at the next invoice. With progressive billing, an
  invoice cut mid-period goes on whichever app the account is on at the
  time. Production moves should be timed for just after an account's
  invoice.
- **Changes after the draft sync.** OpenMeter doesn't run the draft sync
  again when an invoice changes later, because its "synced" marker isn't
  cleared. The provider rewrites the Stripe draft while it can. Once the
  invoice is marked to finalize, a change holds it instead.
- **Fees folded into one price.** A contract's quantity is part of its fee's
  flat price in OpenMeter. That fee reads as 1 × the total, with the
  quantity only in its name (for example "Dedicated server × 3").
