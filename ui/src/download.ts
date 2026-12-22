export function downloadText(value: string, filename: string, type: string) {
	const url = URL.createObjectURL(new Blob([value], { type }));
	const anchor = document.createElement('a');
	anchor.href = url;
	anchor.download = filename;
	anchor.click();
	setTimeout(() => URL.revokeObjectURL(url), 1000);
}
