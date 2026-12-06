// Contracts as data (docs/plan/chord-plugins-node-evaluator.md 10.2): the Go side sends a contract as the normal form its
// fingerprint hashes (kind, params, members, and for remote contracts ticks, each with its schemas' normal forms) with
// its name, version and fingerprint, and `contractOf` declares the Pi contract of it with Pi's own `local`/`remote`.
// The rebuilt contract hashes to the fingerprint it crossed with, or `contractOf` throws: a type that differs from what
// the other side declared is refused as Pi refuses a contract of another fingerprint.
import { event, keyed, local, method, ordered, queries, remote, whileFollowed } from "@earendil-works/chord";

/**
 * A local contract's members as its declaration: `{ state }` is a state schema (wrapped in `whileFollowed` when
 * `followed: true`), `{ event }` an event member (the local marker `event(...)`), `{ keyed }` a keyed member,
 * `{ queries, args }` a queries member and `{ args, result }` a method.
 */
function localMembers(members) {
	return Object.fromEntries(
		Object.entries(members).map(([name, node]) => {
			if (Object.hasOwn(node, "state")) return [name, node.followed ? whileFollowed(node.state) : node.state];
			if (Object.hasOwn(node, "event")) return [name, event(node.event)];
			if (Object.hasOwn(node, "keyed")) return [name, keyed(node.keyed)];
			if (Object.hasOwn(node, "queries")) return [name, queries(node.queries, node.args)];
			if (Object.hasOwn(node, "ordered")) {
				const { item, key, order, direction } = node.ordered;
				return [name, ordered(item, { key, order, direction })];
			}
			return [name, method(node.args, node.result)];
		}),
	);
}

/** A remote contract's members (state, events, methods); a followed state member is wrapped in `whileFollowed`. */
function remoteMembers(members) {
	const state = {};
	const events = {};
	const methods = {};
	for (const [name, node] of Object.entries(members)) {
		if (Object.hasOwn(node, "state")) state[name] = node.followed ? whileFollowed(node.state) : node.state;
		else if (Object.hasOwn(node, "event")) events[name] = node.event;
		else methods[name] = method(node.args, node.result);
	}
	return Object.keys(events).length === 0 ? { state, methods } : { state, events, methods };
}

/**
 * The Pi contract of `data` (`{ name, version, fingerprint, normal }`); it throws when the rebuilt contract does not hash to
 * the fingerprint it crossed with, unless `options.verify` is `false`. A remote contract's `hostAddress` is not part of the
 * fingerprint and is a function of the app that declared it: `options.hostAddress` is it, and a remote contract rebuilt
 * without one cannot be held (its address function throws).
 */
export function contractOf(data, options = {}) {
	const { name, version, fingerprint, normal } = data;
	const params = Object.fromEntries(normal.params);
	const contract =
		normal.kind === "local"
			? local(name, { version, params, members: localMembers(normal.members) })
			: remote(name, {
					version,
					params,
					hostAddress:
						options.hostAddress ??
						(() => {
							throw new Error(`${name}: a remote contract that crossed as data has no host address`);
						}),
					...remoteMembers(normal.members),
					...(normal.ticks && normal.ticks.length > 0
						? {
								ticks: Object.fromEntries(
									normal.ticks.map(({ name: tickName, gives }) => [
										tickName,
										gives && gives.length > 0 ? { gives } : {},
									]),
								),
							}
						: {}),
				});
	if (options.verify !== false && contract.fingerprint !== fingerprint) {
		throw new Error(`${name}: crossed as data with fingerprint ${fingerprint}, rebuilt with ${contract.fingerprint}`);
	}
	return contract;
}

/**
 * `describe` (control): the contract the Node host rebuilds from `request.contract`, as it hashes (unverified): its kind,
 * name, version and fingerprint.
 */
async function describe(request) {
	const { kind, name, version, fingerprint } = contractOf(request.contract, { verify: false });
	return { kind, name, version, fingerprint };
}

export const operations = { describe };
