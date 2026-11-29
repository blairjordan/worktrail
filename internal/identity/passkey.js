"use strict";

const form = document.querySelector("#passkey");
const button = form.querySelector("button");
const error = document.querySelector("#error");
const code = document.querySelector("#code");
const mode = form.dataset.mode;
const fromLink = location.hash.slice(1);
if (fromLink) {
	history.replaceState(null, "", location.pathname + location.search);
	if (code && /^[a-zA-Z0-9_-]{43}$/.test(fromLink)) {
		code.value = fromLink;
		document.querySelector("#code-label").hidden = true;
	}
}

async function post(path, data) {
	const response = await fetch("/identity/" + mode + "/" + path, {
		method: "POST",
		headers: {"Content-Type": "application/json"},
		body: JSON.stringify(data),
	});
	if (!response.ok) {
		throw new Error((await response.text()).trim());
	}
	return response.json();
}

function fromBase64URL(encoded) {
	const base64 = encoded.replace(/-/g, "+").replace(/_/g, "/");
	return Uint8Array.from(atob(base64), character => character.charCodeAt(0));
}

function toBase64URL(buffer) {
	let binary = "";
	for (const byte of new Uint8Array(buffer)) {
		binary += String.fromCharCode(byte);
	}
	return btoa(binary).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

function parseOptions(options, registration) {
	const parse = registration
		? PublicKeyCredential.parseCreationOptionsFromJSON
		: PublicKeyCredential.parseRequestOptionsFromJSON;
	if (parse) {
		return parse.call(PublicKeyCredential, options);
	}
	options.challenge = fromBase64URL(options.challenge);
	if (registration) {
		options.user.id = fromBase64URL(options.user.id);
	}
	for (const descriptor of options.excludeCredentials ?? options.allowCredentials ?? []) {
		descriptor.id = fromBase64URL(descriptor.id);
	}
	return options;
}

function serializeCredential(credential, registration) {
	if (credential.toJSON) {
		return credential.toJSON();
	}
	const response = {clientDataJSON: toBase64URL(credential.response.clientDataJSON)};
	if (registration) {
		response.attestationObject = toBase64URL(credential.response.attestationObject);
		response.transports = credential.response.getTransports?.() ?? [];
	} else {
		response.authenticatorData = toBase64URL(credential.response.authenticatorData);
		response.signature = toBase64URL(credential.response.signature);
		response.userHandle = credential.response.userHandle ? toBase64URL(credential.response.userHandle) : null;
	}
	return {
		id: credential.id,
		rawId: toBase64URL(credential.rawId),
		type: credential.type,
		authenticatorAttachment: credential.authenticatorAttachment,
		clientExtensionResults: credential.getClientExtensionResults(),
		response,
	};
}

form.addEventListener("submit", async event => {
	event.preventDefault();
	error.textContent = "";
	if (!window.PublicKeyCredential || !navigator.credentials) {
		error.textContent = "Open this page in a browser that supports passkeys.";
		return;
	}
	button.disabled = true;
	try {
		const registration = mode !== "login";
		const request = registration ? {token: code.value.trim()} : {return_to: form.dataset.returnTo};
		const options = await post("begin", request);
		const publicKey = parseOptions(options.publicKey, registration);
		const credential = registration
			? await navigator.credentials.create({publicKey})
			: await navigator.credentials.get({publicKey});
		if (!credential) {
			throw new Error("The passkey request was cancelled. Try again.");
		}
		const result = await post("finish", serializeCredential(credential, registration));
		location.assign(result.redirect);
	} catch (failure) {
		error.textContent = failure.name === "NotAllowedError"
			? "The passkey request was cancelled or timed out. Try again."
			: failure.message;
		button.disabled = false;
	}
});
