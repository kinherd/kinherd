// SPDX-License-Identifier: Apache-2.0

package dev.kinherd.client;

/**
 * The hub refused to run the model for money (HTTP 402, docs/MARKETPLACE.md): {@link #INSUFFICIENT_CREDITS} (the
 * wallet cannot cover any eligible listing) or {@link #MAX_PRICE_EXCEEDED} (every listing costs more than
 * {@code maxPrice}). Thrown by {@link GatewayClient#run} when no other path (IPC, fallback) could serve the call.
 */
public class PaymentRequiredException extends GatewayException {
    public static final String INSUFFICIENT_CREDITS = "insufficient_credits", MAX_PRICE_EXCEEDED = "max_price_exceeded";

    public PaymentRequiredException(String code, String message) { super(code, 402, message); }

    public boolean insufficientCredits() { return INSUFFICIENT_CREDITS.equals(code); }

    public boolean maxPriceExceeded() { return MAX_PRICE_EXCEEDED.equals(code); }
}
