#!/usr/bin/env bash
# Fault-injection checks for the LabShop resilience exercise.
#
#   ./chaos.sh             rebuild what changed, then run every check (about 2 minutes)
#   ./chaos.sh RES-5       only the checks of one problem
#   ./chaos.sh --clean     start from empty databases first
#
# Windows: run it in Git Bash. It needs docker and curl, nothing else.
# It only uses the public ports in compose.yaml; it never looks inside your code
# except for one thing: RES-1 checks that the timeout comes from PAYFAST_TIMEOUT_MS.
set -u
cd "$(dirname "$0")"

SHOP=http://localhost:9081
KITCHEN=http://localhost:9082
PAYFAST=http://localhost:9090
TOXI=http://localhost:8474
RABBIT=http://localhost:15673
OUT=chaos-results
mkdir -p "$OUT"

ONLY=""
CLEAN=0
for a in "$@"; do
  case "$a" in
    --clean) CLEAN=1 ;;
    RES-[1-8]) ONLY=$a ;;
    *) echo "usage: ./chaos.sh [--clean] [RES-1 ... RES-8]"; exit 2 ;;
  esac
done
want() { [ -z "$ONLY" ] || [ "$ONLY" = "$1" ]; }

declare -a RESULTS=()
FAILS=0
# one result per problem, printed in order at the end
slot() { local n=${1#RES-}; echo "${n%% *}"; }
pass() { RESULTS[$(slot "$1")]="PASS  $1"; }
fail() { RESULTS[$(slot "$1")]="FAIL  $1"$'\n'"        -> $2"; FAILS=$((FAILS + 1)); }
skip() { RESULTS[$(slot "$1")]="SKIP  $1"$'\n'"        -> $2"; }
todo() { RESULTS[$(slot "$1")]="....  $1"; }

# ---------------------------------------------------------------- helpers
CODE=""; BODY=""; SECS=""
# order KEY JSON  ->  CODE, BODY, SECS
order() {
  local hdr=(-H 'Content-Type: application/json') out
  [ -n "$1" ] && hdr+=(-H "Idempotency-Key: $1")
  out=$(curl -s -m 25 -o "$OUT/body" -w '%{http_code} %{time_total}' "${hdr[@]}" -d "$2" "$SHOP/api/orders")
  CODE=${out%% *}; SECS=${out##* }; BODY=$(cat "$OUT/body" 2>/dev/null)
}
field()     { printf '%s' "${2-$BODY}" | sed -n "s/.*\"$1\": *\"\{0,1\}\([^\",}]*\).*/\1/p" | head -1; }
order_id()  { local id; id=$(field order_id); [ -n "$id" ] || id=$(field id); echo "$id"; }
status_of() { curl -s -m 5 "$SHOP/api/orders/$1" | sed -n 's/.*"status":"\([A-Z_]*\)".*/\1/p'; }
is_status() { [ "$(status_of "$1")" = "$2" ]; }
pf_n()      { curl -s -m 5 "$PAYFAST/admin/requests?$1" | sed -n "s/.*\"$2\":\([0-9]*\).*/\1/p"; }
tickets()   { curl -s -m 5 "$KITCHEN/tickets?order_id=$1" | sed -n 's/.*"tickets":\([0-9]*\).*/\1/p'; }
key()       { echo "chk-$(date +%s%N)-$RANDOM"; }
card()      { printf '4242%012d' $(( $(date +%s%N) / 1000 % 1000000000000 )); }
uuid()      { local n; n=$(date +%s%N); printf '%08x-%04x-4%03x-a%03x-%04x%08x' $((n % 4294967296)) $RANDOM $((RANDOM % 4096)) $((RANDOM % 4096)) $RANDOM $(((n / 7) % 4294967296)); }
short()     { printf '%s' "$1" | tr -d '\n' | cut -c1-110; }
sec()       { awk -v a="$1" 'BEGIN { printf "%.1f", a }'; }
lt()        { awk -v a="$1" -v b="$2" 'BEGIN { exit !(a + 0 < b + 0) }'; }

chaos()   { curl -s -m 5 -X POST "$PAYFAST/admin/chaos" -d "{\"fail_next\":$1,\"fail_status\":${2:-503}}" >/dev/null; }
latency() { curl -s -m 5 -X POST "$TOXI/proxies/payfast/toxics" \
              -d "{\"name\":\"slow\",\"type\":\"latency\",\"stream\":\"downstream\",\"attributes\":{\"latency\":$1}}" >/dev/null; }
calm() {  # remove every fault
  curl -s -m 5 -X POST "$PAYFAST/admin/reset" >/dev/null 2>&1
  curl -s -m 5 -X DELETE "$TOXI/proxies/payfast/toxics/slow" >/dev/null 2>&1
}
# until_ok SECONDS COMMAND...   run COMMAND every half second until it succeeds
until_ok() {
  local end=$(($(date +%s) + $1)); shift
  until "$@"; do
    [ "$(date +%s)" -ge "$end" ] && return 1
    sleep 0.5
  done
}
consumer_up() { curl -s -m 3 -u guest:guest "$RABBIT/api/queues/%2F/kitchen.order-paid" | grep -q '"consumers":[1-9]'; }
shop_up()     { curl -sf -m 3 "$SHOP/ready" >/dev/null; }
has_ticket()  { local t; t=$(tickets "$1"); [ "${t:-0}" -ge 1 ]; }
trap calm EXIT

# ---------------------------------------------------------------- start
echo "[setup] building and starting LabShop (the first build takes a few minutes) ..."
if [ $CLEAN = 1 ]; then docker compose down -v --remove-orphans >/dev/null 2>&1; fi
if ! docker compose up -d --build --wait --wait-timeout 240 >"$OUT/up.log" 2>&1; then
  echo "LabShop did not start. The end of the log:"
  tail -25 "$OUT/up.log"
  docker compose ps -a
  exit 1
fi
if ! until_ok 90 consumer_up; then
  echo "The kitchen is not consuming from RabbitMQ. See: docker compose logs kitchen"
  exit 1
fi
until_ok 30 shop_up
calm

echo "[base] a normal order ..."
order "$(key)" "{\"item_id\":1,\"qty\":1,\"card\":\"$(card)\"}"
if [ "$CODE" != 201 ]; then
  echo "A normal order does not work (HTTP $CODE): $(short "$BODY")"
  echo "Fix that first. See: docker compose logs shop"
  exit 1
fi
BASE_ID=$(order_id)
if ! until_ok 10 has_ticket "$BASE_ID"; then
  echo "note: a normal paid order (#$BASE_ID) got no kitchen ticket. See: docker compose logs kitchen"
fi

# ---------------------------------------------------------------- RES-1, RES-3, RES-4: PayFast is slow
RES1_OK=0
if want RES-1 || want RES-3 || want RES-4; then
  echo "[RES-1/3/4] PayFast answers 8 seconds late ..."
  latency 8000
  C=$(card)
  order "$(key)" "{\"item_id\":2,\"qty\":1,\"card\":\"$C\"}"
  A_CODE=$CODE; A_SECS=$(sec "$SECS"); A_BODY=$BODY; A_ID=$(order_id)
  A_NOW=""; [ -n "$A_ID" ] && A_NOW=$(status_of "$A_ID")
  calm
  A_CHARGES=$(pf_n "card=$C" charges); A_REQ=$(pf_n "card=$C" requests)
  lt "$A_SECS" 6 && RES1_OK=1

  if want RES-1; then
    if [ $RES1_OK = 0 ]; then
      fail "RES-1  the shop waited ${A_SECS}s for a slow PayFast (HTTP $A_CODE)" \
           "while PayFast is slow, every order holds a connection until it gives up. Where is the HTTP client made?"
    elif ! grep -q PAYFAST_TIMEOUT_MS shop/*.go; then
      fail "RES-1  the shop answered in ${A_SECS}s, but the timeout is not read from the environment" \
           "use PAYFAST_TIMEOUT_MS (it is already in compose.yaml), not a number in the code"
    else
      pass "RES-1  PayFast hung for 8s, the shop answered in ${A_SECS}s"
    fi
  fi

  if want RES-3; then
    if [ $RES1_OK = 0 ]; then
      skip "RES-3" "fix RES-1 first: without a timeout there is never a second attempt"
    elif [ "$A_CHARGES" = 1 ]; then
      pass "RES-3  $A_REQ attempts, one charge: every attempt carried the same Idempotency-Key"
    else
      fail "RES-3  PayFast charged this card $A_CHARGES times for ONE order ($A_REQ attempts)" \
           "PayFast keeps one charge per Idempotency-Key. What key does each attempt send?"
    fi
  fi
fi

# ---------------------------------------------------------------- RES-2 (and RES-4): PayFast says no
if want RES-2 || want RES-4; then
  echo "[RES-2] a declined card, short hiccups, and a PayFast that keeps failing ..."
  calm
  # a) a declined card is a real answer
  order "$(key)" '{"item_id":1,"qty":1,"card":"4000000000000002"}'
  D_CODE=$CODE; D_ID=$(order_id); D_REQ=$(pf_n "order_id=${D_ID:-0}" requests)
  # b) two 503s, then fine
  C=$(card); chaos 2
  order "$(key)" "{\"item_id\":1,\"qty\":2,\"card\":\"$C\"}"
  T_CODE=$CODE; T_REQ=$(pf_n "card=$C" requests)
  # c) three orders that each meet one 503: how long does each wait before attempt 2?
  J_IDS=""
  for i in 1 2 3; do
    chaos 1
    order "$(key)" "{\"item_id\":3,\"qty\":1,\"card\":\"$(card)\"}"
    J_IDS="$J_IDS $(order_id)"
  done
  # d) PayFast answers 503 to everything
  C2=$(card); chaos 50
  order "$(key)" "{\"item_id\":1,\"qty\":3,\"card\":\"$C2\"}"
  P_CODE=$CODE; P_SECS=$(sec "$SECS"); P_BODY=$BODY; P_ID=$(order_id); P_REQ=$(pf_n "card=$C2" requests)
  calm

  LOG=$(docker compose logs --no-log-prefix shop 2>/dev/null)
  WAITS=""
  for id in $J_IDS; do
    w=$(printf '%s\n' "$LOG" | grep "payfast order=$id attempt=1 " | sed -n 's/.*next_wait=\([0-9]*\)ms.*/\1/p' | tail -1)
    WAITS="$WAITS ${w:-?}"
  done
  WAITS=${WAITS# }

  if want RES-2; then
    why=()
    if [ "$D_CODE" != 402 ] || [ "${D_REQ:-0}" != 1 ]; then
      why+=("a declined card got HTTP $D_CODE after ${D_REQ:-?} calls to PayFast; 402 is a real answer, asking again will not change it")
    fi
    if [ "$T_CODE" != 201 ] || [ "${T_REQ:-0}" != 3 ]; then
      why+=("two 503s then success should be PAID on attempt 3; got HTTP $T_CODE after ${T_REQ:-?} attempts")
    fi
    if [ "${P_REQ:-99}" -gt 3 ] || ! lt "$P_SECS" 6; then
      why+=("a PayFast that always says 503 got ${P_REQ:-?} attempts in ${P_SECS}s; cap the attempts at 3")
    fi
    case " $WAITS " in
      *"?"*) why+=("no 'payfast order=N attempt=1 ... next_wait=Xms' log line for the 503 orders; keep that log line as it is") ;;
      *) set -- $WAITS
         if [ "$1" = "$2" ] && [ "$2" = "$3" ]; then
           why+=("the waits before attempt 2 were $1, $2 and $3 ms: the same every time means no jitter")
         elif [ "$1" -gt 1000 ] || [ "$2" -gt 1000 ] || [ "$3" -gt 1000 ]; then
           why+=("the waits before attempt 2 were [$WAITS] ms; keep the first wait short (a few hundred ms)")
         fi ;;
    esac
    if [ ${#why[@]} = 0 ]; then
      pass "RES-2  declined: 1 call; 503 x2: paid on attempt 3; waits [$WAITS] ms; 503 forever: $P_REQ attempts in ${P_SECS}s"
    else
      msg="${why[0]}"
      for w in "${why[@]:1}"; do msg="$msg"$'\n'"        -> $w"; done
      fail "RES-2  the retry policy" "$msg"
    fi
  fi

  if want RES-4; then
    if [ $RES1_OK = 0 ] && want RES-1; then
      skip "RES-4" "fix RES-1 first: without a timeout there is no ambiguity to handle"
    elif [ $RES1_OK = 0 ]; then
      skip "RES-4" "run all checks (./chaos.sh) or fix RES-1 first"
    elif [ "$A_CODE" != 504 ] || ! printf '%s' "$A_BODY" | grep -q UPSTREAM_TIMEOUT; then
      fail "RES-4  after the timeout the shop answered HTTP $A_CODE: $(short "$A_BODY")" \
           "a timeout means 'I don't know', not 'it failed'. Expected 504 with code UPSTREAM_TIMEOUT"
    elif [ "$A_NOW" != PAYMENT_UNKNOWN ]; then
      fail "RES-4  right after the timeout, order #$A_ID was $A_NOW" \
           "PayFast may have charged it. Expected PAYMENT_UNKNOWN, so the reconciler can find out"
    elif ! until_ok 15 is_status "$A_ID" PAID; then
      fail "RES-4  order #$A_ID is still $(status_of "$A_ID") 15s after PayFast recovered" \
           "PayFast has a charge for it; the reconciler (shop/reconcile.go) should mark it PAID"
    elif [ "$P_CODE" != 503 ] || [ "$(status_of "$P_ID")" != FAILED ]; then
      fail "RES-4  PayFast refused 3 times (503) and the shop answered HTTP $P_CODE, order $(status_of "$P_ID")" \
           "here we DO know: nothing was charged. Expected 503 SERVICE_UNAVAILABLE and FAILED"
    else
      pass "RES-4  timeout: 504 + PAYMENT_UNKNOWN, then PAID by the reconciler; 503 x3: 503 + FAILED"
    fi
  fi
fi

# ---------------------------------------------------------------- RES-5: Idempotency-Key on our own API
if want RES-5; then
  echo "[RES-5] the same request twice, a changed request, five at once ..."
  calm
  K=$(key); C=$(card)
  order "$K" "{\"item_id\":2,\"qty\":2,\"card\":\"$C\"}"; R1_CODE=$CODE; R1_ID=$(order_id)
  order "$K" "{\"item_id\":2,\"qty\":2,\"card\":\"$C\"}"; R2_CODE=$CODE; R2_ID=$(order_id)
  SEQ_CHARGES=$(pf_n "card=$C" charges)
  order "$K" "{\"item_id\":2,\"qty\":5,\"card\":\"$C\"}"; R3_CODE=$CODE; R3_BODY=$BODY

  K2=$(key); C2=$(card); U="$SHOP/api/orders"
  PAR_CODES=$(curl -s -m 25 -Z --parallel-immediate --parallel-max 5 -w '%{http_code} ' \
      -H 'Content-Type: application/json' -H "Idempotency-Key: $K2" \
      -d "{\"item_id\":1,\"qty\":1,\"card\":\"$C2\"}" \
      -o /dev/null "$U" -o /dev/null "$U" -o /dev/null "$U" -o /dev/null "$U" -o /dev/null "$U")
  PAR_REQ=$(pf_n "card=$C2" requests); PAR_CHARGES=$(pf_n "card=$C2" charges)

  why=()
  if [ "$R1_CODE" != 201 ] || [ "$R2_CODE" != 201 ] || [ "$R1_ID" != "$R2_ID" ] || [ "$SEQ_CHARGES" != 1 ]; then
    why+=("the same key and body twice: HTTP $R1_CODE (#$R1_ID) then HTTP $R2_CODE (#$R2_ID), $SEQ_CHARGES charge(s); expected the same answer and one charge")
  fi
  if [ "$R3_CODE" != 409 ] || ! printf '%s' "$R3_BODY" | grep -q IDEMPOTENCY_KEY_REUSED; then
    why+=("the same key with a different body got HTTP $R3_CODE; expected 409 with code IDEMPOTENCY_KEY_REUSED")
  fi
  if [ "${PAR_REQ:-0}" != 1 ]; then
    why+=("five requests at the same moment with one key: PayFast was called ${PAR_REQ:-?} times, charged ${PAR_CHARGES:-?} (answers: ${PAR_CODES% }); look-then-save is a race")
  fi
  if [ ${#why[@]} = 0 ]; then
    pass "RES-5  same key: same answer, one charge; other body: 409; five at once: one charge (answers: ${PAR_CODES% })"
  else
    msg="${why[0]}"
    for w in "${why[@]:1}"; do msg="$msg"$'\n'"        -> $w"; done
    fail "RES-5  Idempotency-Key (GEN-07)" "$msg"
  fi
fi

# ---------------------------------------------------------------- RES-6: the broker is down
if want RES-6; then
  echo "[RES-6] RabbitMQ is stopped while three orders are paid (takes ~30s) ..."
  calm
  docker compose stop rabbitmq >/dev/null 2>&1
  E_IDS=""; E_CODES=""
  for i in 1 2 3; do
    order "$(key)" "{\"item_id\":2,\"qty\":1,\"card\":\"$(card)\"}"
    E_CODES="$E_CODES $CODE"; E_IDS="$E_IDS $(order_id)"
  done
  docker compose start rabbitmq >/dev/null 2>&1
  until_ok 90 consumer_up
  all_tickets() { local id; for id in $E_IDS; do [ "$(tickets "$id")" = 1 ] || return 1; done; }
  if [ "$E_CODES" != " 201 201 201" ]; then
    fail "RES-6  with RabbitMQ down, the orders answered:$E_CODES" \
         "the card was charged; a broker outage must not turn a paid order into an error"
  elif until_ok 30 all_tickets; then
    pass "RES-6  3 orders paid while RabbitMQ was down; the kitchen got all 3 after it came back"
  else
    n=0
    for id in $E_IDS; do has_ticket "$id" && n=$((n + 1)); done
    fail "RES-6  3 orders were paid while RabbitMQ was down; the kitchen got $n of them" \
         "those events are gone for good. Saving to the database, then publishing, is a dual write"
  fi
fi

# ---------------------------------------------------------------- RES-7: the same event twice
if want RES-7; then
  echo "[RES-7] the broker delivers one event twice ..."
  EID=$(uuid); OID=$((900000000 + RANDOM))
  EV="{\"event_id\":\"$EID\",\"type\":\"OrderPaid\",\"occurred_at\":\"2026-12-01T10:00:00Z\",\"producer\":\"shop\",\"data\":{\"order_id\":$OID,\"item_id\":2,\"qty\":1}}"
  MSG="{\"properties\":{\"delivery_mode\":2,\"content_type\":\"application/json\",\"message_id\":\"$EID\"},\"routing_key\":\"shop.OrderPaid\",\"payload\":\"${EV//\"/\\\"}\",\"payload_encoding\":\"string\"}"
  for i in 1 2; do
    curl -s -m 5 -u guest:guest -H 'Content-Type: application/json' -X POST \
      "$RABBIT/api/exchanges/%2F/labshop.events/publish" -d "$MSG" >"$OUT/publish$i"
  done
  until_ok 10 has_ticket "$OID"
  sleep 2
  T=$(tickets "$OID")
  ACK=$(curl -s -m 5 -u guest:guest "$RABBIT/api/consumers" | grep -o '"ack_required":[a-z]*' | head -1)
  why=()
  if ! grep -q '"routed":true' "$OUT/publish1"; then
    why+=("could not publish the test event: $(short "$(cat "$OUT/publish1")")")
  elif [ "${T:-0}" != 1 ]; then
    why+=("one event delivered twice made ${T:-?} tickets for order $OID (two coffees, one payment)")
  fi
  if [ "$ACK" != '"ack_required":true' ]; then
    why+=("the kitchen consumes with autoAck: the broker forgets a message once it is delivered, so a crash before the commit loses it")
  fi
  if [ ${#why[@]} = 0 ]; then
    pass "RES-7  one event delivered twice: one ticket; messages are acked by the kitchen"
  else
    msg="${why[0]}"
    for w in "${why[@]:1}"; do msg="$msg"$'\n'"        -> $w"; done
    fail "RES-7  idempotent consumer" "$msg"
  fi
fi

# ---------------------------------------------------------------- RES-8 (optional): circuit breaker
if want RES-8; then
  echo "[RES-8, optional] PayFast stays slow for five orders ..."
  calm; latency 5000
  FAST=""; FAST_SECS=""
  for i in 1 2 3 4 5; do
    order "$(key)" "{\"item_id\":1,\"qty\":1,\"card\":\"$(card)\"}"
    if [ "$CODE" = 503 ] && lt "$SECS" 0.3; then FAST=$i; FAST_SECS=$(sec "$SECS"); break; fi
  done
  calm
  paid_again() { order "$(key)" "{\"item_id\":1,\"qty\":1,\"card\":\"$(card)\"}"; [ "$CODE" = 201 ]; }
  if [ -z "$FAST" ]; then
    todo "RES-8  (optional) not done: all five orders waited for the slow PayFast"
  elif until_ok 20 paid_again; then
    pass "RES-8  (optional) order $FAST failed fast (${FAST_SECS}s, 503); orders were paid again after PayFast recovered"
  else
    fail "RES-8  (optional) the circuit opened but never closed again" \
         "after a cool-down, let one trial call through (half-open)"
  fi
fi

# ---------------------------------------------------------------- report
echo
echo "================ LabShop chaos results ================"
for r in "${RESULTS[@]}"; do echo "$r"; done
REQUIRED=$(printf '%s\n' "${RESULTS[@]}" | grep -c '^PASS  RES-[1-7]')
echo "======================================================="
if [ -z "$ONLY" ]; then echo "$REQUIRED of 7 required problems pass"; fi
echo "Service logs: docker compose logs shop   (or kitchen, payfast)"

if [ -n "${GITHUB_STEP_SUMMARY:-}" ]; then
  {
    echo "### LabShop chaos results"
    echo '```'
    for r in "${RESULTS[@]}"; do echo "$r"; done
    echo '```'
    [ -z "$ONLY" ] && echo "**$REQUIRED of 7 required problems pass**"
  } >>"$GITHUB_STEP_SUMMARY"
fi
[ $FAILS = 0 ]
