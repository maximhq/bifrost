// Side-effect import through the edition alias: fills the registry with the
// Circuit Breaker store before the view first renders.
import "@enterprise/lib/registrations/circuitBreaker";
import CircuitBreakerView from "@enterprise/components/circuit-breaker/circuitBreakerView";

export default function CircuitBreakerPage() {
	return (
		<div className="no-padding-parent w-full p-4">
			<CircuitBreakerView />
		</div>
	);
}