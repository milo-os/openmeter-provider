"""What a contract's first invoice charges for one monthly fee billed in
advance, worked out independently of the provider.

    python3 expected.py FEE DAY STARTS_AT MOVED_AT

The contract bills on DAY of each month and started at STARTS_AT; the
account moved onto it at MOVED_AT. Its first period runs from STARTS_AT to
the first billing date after MOVED_AT, and the fee is charged for every
month in it, a month it covers in part charged for the share of the
month's time it covers. Rounded to the cent once, half up.

Prints {"amount": "...", "from": STARTS_AT, "to": <first billing date>}.
"""

import json
import sys
from datetime import datetime, timezone
from decimal import ROUND_HALF_UP, Decimal
from fractions import Fraction


def parse(s):
    return datetime.fromisoformat(s.replace("Z", "+00:00")).astimezone(timezone.utc)


def billing_date(year, month, day):
    year += (month - 1) // 12
    month = (month - 1) % 12 + 1
    return datetime(year, month, day, tzinfo=timezone.utc)


def main():
    fee, day = Decimal(sys.argv[1]), int(sys.argv[2])
    starts_at, moved_at = parse(sys.argv[3]), parse(sys.argv[4])

    # The billing date on or before the start, then each one after it.
    year, month = starts_at.year, starts_at.month
    if starts_at < billing_date(year, month, day):
        month -= 1
    dates = [billing_date(year, month, day)]
    while dates[-1] <= max(starts_at, moved_at):
        month += 1
        dates.append(billing_date(year, month, day))

    total = Fraction(0)
    for begin, end in zip(dates, dates[1:]):
        covered = end - max(begin, starts_at)
        if covered.total_seconds() <= 0:
            continue
        total += Fraction(fee) * Fraction(int(covered.total_seconds()), int((end - begin).total_seconds()))
    amount = (Decimal(total.numerator) / Decimal(total.denominator)).quantize(Decimal("0.01"), rounding=ROUND_HALF_UP)
    print(json.dumps({"amount": str(amount), "from": sys.argv[3], "to": dates[-1].strftime("%Y-%m-%dT%H:%M:%SZ")}))


if __name__ == "__main__":
    main()
