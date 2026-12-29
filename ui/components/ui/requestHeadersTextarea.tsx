import { Textarea } from "@/components/ui/textarea";
import { parseArrayFromText } from "@/lib/utils/array";
import { type ComponentProps, useEffect, useRef, useState } from "react";

// The rest of the textarea props are forwarded, so FormControl's id and aria-* reach the textarea.
interface RequestHeadersTextareaProps extends Omit<ComponentProps<typeof Textarea>, "value" | "onChange"> {
	value: string[];
	onChange: (value: string[]) => void;
}

export function RequestHeadersTextarea({ value, onChange, disabled, className, placeholder, ...rest }: RequestHeadersTextareaProps) {
	const [text, setText] = useState(() => (value ?? []).join(", "));
	const textRef = useRef(text);
	textRef.current = text;

	useEffect(() => {
		if (parseArrayFromText(textRef.current).join(",") !== (value ?? []).join(",")) {
			setText((value ?? []).join(", "));
		}
	}, [value]);

	return (
		<Textarea
			{...rest}
			className={className}
			placeholder={placeholder}
			disabled={disabled}
			value={text}
			onChange={(e) => {
				setText(e.target.value);
				onChange(parseArrayFromText(e.target.value));
			}}
		/>
	);
}